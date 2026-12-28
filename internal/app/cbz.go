package app

import (
	"archive/zip"
	"bytes"
	"fmt"
)

// PageFile is the name of a page in the export and in the archive, without
// the extension. Zero-padded, so readers that sort by name keep the order.
func PageFile(number int) string { return fmt.Sprintf("page-%03d", number) }

// BuildCBZ packs pages, PNG files in reading order, into a comic book
// archive. The same pages always give the same bytes: entries are in page
// order and carry no time. PNG is already compressed, so it is only stored.
func BuildCBZ(pages [][]byte) ([]byte, error) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for i, page := range pages {
		w, err := zw.CreateHeader(&zip.FileHeader{Name: PageFile(i+1) + ".png", Method: zip.Store})
		if err != nil {
			return nil, fmt.Errorf("add page %d: %w", i+1, err)
		}
		if _, err := w.Write(page); err != nil {
			return nil, fmt.Errorf("add page %d: %w", i+1, err)
		}
	}
	if err := zw.Close(); err != nil {
		return nil, fmt.Errorf("finish archive: %w", err)
	}
	return buf.Bytes(), nil
}
