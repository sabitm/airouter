"""Optional mitmproxy addon for controlled local or remote egress."""

from __future__ import annotations

import logging
from collections import namedtuple
from datetime import timedelta
from pathlib import Path
from urllib.parse import urlsplit

from mitmproxy import ctx, http
from mitmproxy.exceptions import OptionsError
from mitmproxy.proxy.server_hooks import ServerConnectionHookData

HOP_BY_HOP = {
    b"connection", b"host", b"keep-alive", b"proxy-connection",
    b"proxy-authenticate", b"proxy-authorization", b"te", b"trailer",
    b"transfer-encoding", b"upgrade",
}

# Bun 1.4.4 ClientHello values. BoringSSL re-sorts the four ECDHE CBC suites,
# so the emitted order differs slightly; the set is exact, so JA4 matches Bun.
BUN_SIGALGS = (
    "ecdsa_secp256r1_sha256:rsa_pss_rsae_sha256:rsa_pkcs1_sha256:"
    "ecdsa_secp384r1_sha384:rsa_pss_rsae_sha384:rsa_pkcs1_sha384:"
    "rsa_pss_rsae_sha512:rsa_pkcs1_sha512:ed25519:"
    "ecdsa_secp521r1_sha512:rsa_pkcs1_sha1"
)
BUN_CIPHERS = ":".join([
    "TLS_AES_128_GCM_SHA256",
    "TLS_AES_256_GCM_SHA384",
    "TLS_CHACHA20_POLY1305_SHA256",
    "ECDHE-ECDSA-AES128-GCM-SHA256",
    "ECDHE-RSA-AES128-GCM-SHA256",
    "ECDHE-ECDSA-AES256-GCM-SHA384",
    "ECDHE-RSA-AES256-GCM-SHA384",
    "ECDHE-ECDSA-CHACHA20-POLY1305",
    "ECDHE-RSA-CHACHA20-POLY1305",
    "ECDHE-RSA-AES128-SHA",
    "ECDHE-ECDSA-AES128-SHA",
    "ECDHE-RSA-AES256-SHA",
    "ECDHE-ECDSA-AES256-SHA",
    "AES128-GCM-SHA256",
    "AES256-GCM-SHA384",
    "AES128-SHA",
    "AES256-SHA",
])
BUN_CURVES = "X25519MLKEM768:X25519:P-256:P-384"


Origin = namedtuple("Origin", "scheme host port base")


def origin_matches(origin: Origin, request: http.Request) -> bool:
    return (
        request.scheme == origin.scheme
        and request.host.strip("[]").lower() == origin.host
        and request.port == origin.port
    )


def split_origins(raw: str) -> list[str]:
    return [part.strip() for part in raw.split(",") if part.strip()]


def parse_origin(raw: str, mode: str) -> Origin:
    parts = urlsplit(raw)
    scheme = parts.scheme.lower()
    if scheme not in {"http", "https"}:
        raise OptionsError("Egress origins must start with http:// or https://")
    if not parts.hostname or parts.username or parts.password:
        raise OptionsError("Egress origins need a host and must not contain credentials")
    if parts.path not in {"", "/"} or parts.query or parts.fragment:
        raise OptionsError("Egress origins must not contain a path, query, or fragment")
    try:
        port = parts.port
    except ValueError as exc:
        raise OptionsError("Egress origin has an invalid port") from exc

    host = parts.hostname.lower()
    if "*" in host:
        raise OptionsError("Wildcards are not supported in egress origins")
    if port is None:
        if mode == "local":
            raise OptionsError("Local egress origins require an explicit port")
        port = 443 if scheme == "https" else 80
    if not 1 <= port <= 65535:
        raise OptionsError("Egress origin port is out of range")

    if mode == "local":
        if host not in {"127.0.0.1", "::1"}:
            raise OptionsError("Local egress origins must use 127.0.0.1 or [::1]")
    elif scheme != "https":
        raise OptionsError("Remote egress origins must use https")

    hostpart = f"[{host}]" if ":" in host else host
    base = f"{scheme}://{hostpart}"
    if (scheme, port) not in {("http", 80), ("https", 443)}:
        base += f":{port}"
    return Origin(scheme, host, port, base)


def configured_origins(opts) -> tuple[str, list[Origin]]:
    mode = (opts.egress_mode or "").strip().lower()
    if mode not in {"local", "remote"}:
        raise OptionsError("egress_mode must be local or remote")

    raw_origins = split_origins(opts.egress_origins or "")
    legacy = (opts.egress_origin or "").strip()
    if raw_origins and legacy:
        raise OptionsError("Set egress_origins or egress_origin, not both")
    if legacy:
        if mode != "local":
            raise OptionsError("egress_origin is only for local mode; use egress_origins")
        raw_origins = [legacy]
    if not raw_origins:
        raise OptionsError("egress_origins is required")

    origins = [parse_origin(raw, mode) for raw in raw_origins]
    return mode, list(dict.fromkeys(origins))


def end_to_end(fields, extra=()):
    blocked = HOP_BY_HOP | set(extra)
    for name, value in fields:
        if name.lower() == b"connection":
            blocked.update(token.strip().lower() for token in value.split(b","))
    return [(k, v) for k, v in fields if k.lower() not in blocked]


def configured_profile(opts) -> str:
    impersonate = (opts.egress_impersonate or "").strip()
    profile = (opts.egress_profile or "").strip()
    if impersonate and profile and impersonate.lower() != profile.lower():
        raise OptionsError("Set egress_impersonate or its egress_profile alias, not both")
    return impersonate or profile


def canonical_wreq_profile(profile: str) -> str:
    if profile.lower() == "bun":
        return "bun"
    from wreq import Emulation
    from wreq.emulation import Profile

    for name in dir(Emulation):
        preset = getattr(Emulation, name)
        if name.lower() == profile.lower() and isinstance(preset, Profile):
            return name
    raise OptionsError(f"Unknown wreq profile: {profile}")


def wreq_kwargs(profile: str) -> dict:
    from wreq import AlpnProtocol, Emulation, KeyShare, TlsOptions
    from wreq.emulation import Profile

    if profile == "bun":
        return {
            "emulation": Emulation.Chrome131,
            "tls_options": TlsOptions(
                alpn_protocols=[AlpnProtocol.HTTP1],
                alps_protocols=[],
                enable_ech_grease=False,
                grease_enabled=False,
                permute_extensions=False,
                session_ticket=True,
                enable_ocsp_stapling=True,
                enable_signed_cert_timestamps=True,
                sigalgs_list=BUN_SIGALGS,
                cipher_list=BUN_CIPHERS,
                preserve_tls13_cipher_list=True,
                curves_list=BUN_CURVES,
                key_shares=[KeyShare.X25519_MLKEM768, KeyShare.X25519],
            ),
        }

    preset = getattr(Emulation, profile, None)
    if not isinstance(preset, Profile):
        raise ValueError(f"Unknown wreq profile: {profile}")
    return {"emulation": preset}


async def fetch_curl(method, url, headers, body, profile, timeout, ca):
    from curl_cffi import CurlOpt
    from curl_cffi.requests import AsyncSession

    async with AsyncSession(
        impersonate=profile, default_headers=False, trust_env=False,
        verify=ca or True, timeout=timeout, allow_redirects=False,
        curl_options={CurlOpt.PROXY: b"", CurlOpt.HTTP_CONTENT_DECODING: 0},
    ) as client:
        response = await client.request(
            method, url, headers=headers, data=body, accept_encoding=None,
        )
        fields = [(k, v or b"") for k, v in response.headers.raw]
        return response.status_code, fields, response.content


async def fetch_wreq(method, url, headers, body, profile, timeout, ca):
    from wreq import Client, HeaderMap, Method, Policy

    request_headers = HeaderMap()
    for name, value in headers:
        request_headers.append(name.decode("ascii"), value.decode("latin-1"))
    async with Client(
        no_proxy=True, redirect=Policy.none(),
        tls_verify=Path(ca) if ca else True, timeout=timedelta(seconds=timeout),
        gzip=False, brotli=False, deflate=False, zstd=False,
        **wreq_kwargs(profile),
    ) as client:
        async with client.request(
            getattr(Method, method), url, headers=request_headers, body=body,
        ) as response:
            fields = [
                (name, bytes(value))
                for name in (bytes(key) for key in response.headers.keys())
                for value in response.headers.get_all(name.decode("ascii"))
            ]
            return response.status.as_int(), fields, bytes(await response.bytes())


class ControlledEgress:
    def __init__(self) -> None:
        self._mode = "local"
        self._origins: list[Origin] = []
        self._profile = ""

    def load(self, loader):
        loader.add_option("egress_mode", str, "local", "Egress mode: local or remote.")
        loader.add_option("egress_origins", str, "", "Comma-separated exact egress origins.")
        loader.add_option("egress_origin", str, "", "Legacy single exact egress origin.")
        loader.add_option("egress_engine", str, "curl_cffi", "Egress engine: curl_cffi or wreq.")
        loader.add_option("egress_impersonate", str, "", "Client profile. Empty selects the engine default.")
        loader.add_option("egress_profile", str, "", "Alias for egress_impersonate.")
        loader.add_option("egress_timeout", int, 20, "Origin request timeout in seconds.")
        loader.add_option("egress_ca", str, "", "PEM file for the origin's CA. Verification stays on.")

    def configure(self, updated):
        opts = ctx.options
        self._mode, self._origins = configured_origins(opts)
        if opts.connection_strategy != "lazy" or opts.upstream_cert:
            raise OptionsError("Egress requires connection_strategy=lazy and upstream_cert=false")
        if opts.egress_engine not in {"curl_cffi", "wreq"} or opts.egress_timeout < 1:
            raise OptionsError("Egress requires a known engine and a positive timeout")
        if opts.egress_ca and not Path(opts.egress_ca).is_file():
            raise OptionsError(f"egress_ca is not a file: {opts.egress_ca}")
        self._profile = configured_profile(opts)
        if self._profile.lower() == "bun" and opts.egress_engine != "wreq":
            raise OptionsError("The bun profile requires egress_engine=wreq")
        if opts.egress_engine == "wreq" and self._profile:
            self._profile = canonical_wreq_profile(self._profile)

    def server_connect(self, data: ServerConnectionHookData) -> None:
        # Block native forwarding even for unmatched or non-HTTP flows.
        data.server.error = "Controlled egress does not allow native upstream connections"

    async def request(self, flow: http.HTTPFlow) -> None:
        if flow.response is not None:
            return
        request = flow.request
        origin = next((item for item in self._origins if origin_matches(item, request)), None)
        path = request.path or "/"
        if origin is None or not path.startswith("/"):
            flow.response = http.Response.make(403, b"Destination is outside configured egress origins\n")
            return
        if request.headers.get("upgrade") or request.method == "CONNECT":
            flow.response = http.Response.make(400, b"Egress does not support protocol upgrades\n")
            return
        if request.raw_content is None:
            flow.response = http.Response.make(400, b"Egress requires a buffered request\n")
            return

        opts = ctx.options
        engine = opts.egress_engine
        if engine == "curl_cffi":
            fetch, default = fetch_curl, "chrome"
        else:
            fetch, default = fetch_wreq, "Chrome131"
        profile = self._profile or default
        flow.metadata.update(
            egress_mode=self._mode,
            egress_engine=engine,
            egress_impersonate=profile,
            egress_target=origin.base,
        )
        try:
            status, headers, body = await fetch(
                request.method, origin.base + path,
                end_to_end(request.headers.fields), request.raw_content or None,
                profile, opts.egress_timeout, opts.egress_ca,
            )
            response = http.Response.make(status, body)
            response.headers = http.Headers(end_to_end(headers, {b"content-length"}))
            if request.method == "HEAD" or status == 304:
                length = http.Headers(headers).get("content-length")
                if length is not None:
                    response.headers["content-length"] = length
            elif status >= 200 and status != 204:
                response.headers["content-length"] = str(len(body))
            flow.response = response
        except Exception as exc:
            name = type(exc).__name__
            logging.warning("Egress fetch failed (%s): %s", engine, name)
            flow.metadata["egress_error"] = name
            flow.response = http.Response.make(502, b"Egress fetch failed. See mitmdump.log.\n")


addons = [ControlledEgress()]
