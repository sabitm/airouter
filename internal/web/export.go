package web

import (
	"bytes"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"airouter/internal/store"
)

// maxCustomExportFormBytes bounds the checkbox form. Selections are only IDs;
// a limit this size still allows thousands of providers in one request.
const maxCustomExportFormBytes = 64 << 10

type customExportSelection struct {
	ProviderIDs []int64
	ComboIDs    []int64
}

func exportIDSet(ids []int64) map[int64]bool {
	if len(ids) == 0 {
		return nil
	}
	out := make(map[int64]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}
	return out
}

func (h *Handler) exportCustom(w http.ResponseWriter, r *http.Request) {
	selection, err := parseCustomExportSelection(w, r)
	if err != nil {
		h.renderSettingsPage(w, r, http.StatusBadRequest, err.Error(), selection.ProviderIDs, selection.ComboIDs)
		return
	}

	// Build the whole file before sending success headers. A validation or
	// read failure must not produce a partial attachment.
	var buf bytes.Buffer
	if err := h.store.ExportSelection(r.Context(), &buf, selection.ProviderIDs, selection.ComboIDs); err != nil {
		if errors.Is(err, store.ErrInvalidExportSelection) {
			h.renderSettingsPage(w, r, http.StatusBadRequest, exportSelectionErrorText(err), selection.ProviderIDs, selection.ComboIDs)
			return
		}
		h.logger.Error("custom_export_failed", "error", err)
		h.renderSettingsPage(w, r, http.StatusInternalServerError,
			"Export failed. Check the server log and retry.", selection.ProviderIDs, selection.ComboIDs)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", `attachment; filename="airouter-config-selected.json"`)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

func exportSelectionErrorText(err error) string {
	prefix := store.ErrInvalidExportSelection.Error() + ": "
	msg := err.Error()
	if strings.HasPrefix(msg, prefix) {
		return strings.TrimPrefix(msg, prefix)
	}
	return "Invalid export selection. Refresh and select again."
}

func parseCustomExportSelection(w http.ResponseWriter, r *http.Request) (customExportSelection, error) {
	var selection customExportSelection
	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, maxCustomExportFormBytes)
	}
	if err := r.ParseForm(); err != nil {
		return selection, errors.New("invalid selection form; refresh and select again")
	}

	// PostForm contains body fields only. Query parameters must not silently
	// widen a POST selection.
	providerIDs, providerErr := parseExportSelectionIDs(r.PostForm["providers"])
	comboIDs, comboErr := parseExportSelectionIDs(r.PostForm["combos"])
	selection.ProviderIDs, selection.ComboIDs = providerIDs, comboIDs
	if providerErr != nil {
		return selection, providerErr
	}
	if comboErr != nil {
		return selection, comboErr
	}
	if len(providerIDs) == 0 && len(comboIDs) == 0 {
		return selection, errors.New("select at least one provider or combo")
	}
	return selection, nil
}

func parseExportSelectionIDs(values []string) ([]int64, error) {
	seen := make(map[int64]bool, len(values))
	out := make([]int64, 0, len(values))
	for _, raw := range values {
		id, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
		if err != nil || id <= 0 {
			return out, errors.New("selection contains an invalid ID; refresh and select again")
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out, nil
}
