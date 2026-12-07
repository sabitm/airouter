package harlog

import (
	"bytes"
	"context"
	"io"
	"strconv"
	"testing"
	"time"
)

func BenchmarkHARDownloadExport(b *testing.B) {
	const entries = 2000
	body := bytes.Repeat([]byte("x"), 32<<10)
	ctrl := NewController(true, "bench", discardLogger())
	rec := ctrl.FileRecorder()
	start := time.Now()
	for i := 0; i < entries; i++ {
		pageID := "page_" + strconv.Itoa(i)
		rec.EnsurePage(pageID, "bench", start)
		rec.Record(RecordInput{
			PageID:    pageID,
			StartedAt: start,
			Method:    "POST",
			URL:       "http://bench/v1/messages",
			Status:    200,
			ReqBody:   body,
			RespBody:  body,
		})
	}
	wireBytes := int64(entries * 2 * len(body))

	b.Run("buffered_pretty", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(wireBytes)
		for i := 0; i < b.N; i++ {
			data, err := ctrl.Download()
			if err != nil {
				b.Fatal(err)
			}
			if len(data) == 0 {
				b.Fatal("empty document")
			}
		}
	})

	b.Run("streamed_compact", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(wireBytes)
		for i := 0; i < b.N; i++ {
			export, err := ctrl.PrepareDownload()
			if err != nil {
				b.Fatal(err)
			}
			if err := export.WriteJSON(context.Background(), io.Discard); err != nil {
				b.Fatal(err)
			}
		}
	})
}
