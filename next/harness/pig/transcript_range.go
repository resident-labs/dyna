package pig

import (
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/resident-labs/dyna/contract"
)

// TranscriptReader reads only acknowledged transcript bytes.
type TranscriptReader struct {
	Dir    string
	Acked  map[string]int64
	Steers map[contract.DeliverySeq]bool // deliveries to place among the items, where Pi read them
}

func (r TranscriptReader) open(path string, start int64, end *int64) (*os.File, *io.SectionReader, error) {
	ack, ok := r.Acked[path]
	if !ok {
		return nil, nil, nil
	}
	file, err := os.Open(filepath.Join(r.Dir, path))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if end != nil {
		ack = min(ack, *end)
	}
	return file, io.NewSectionReader(file, start, max(0, ack-start)), nil
}

// Read decodes a bounded range from one acknowledged transcript file.
func (r TranscriptReader) Read(path string, start int64, end *int64, deliveries map[contract.DeliverySeq]contract.TurnID, item string, skip, limit int) ([]TranscriptItem, int, bool, error) {
	return r.read(path, start, end, deliveries, item, skip, limit, pageItems)
}

// ReadRecent retains a bounded recent window and the last assistant text.
func (r TranscriptReader) ReadRecent(path string, start int64, end *int64, deliveries map[contract.DeliverySeq]contract.TurnID, limit int) ([]TranscriptItem, int, bool, error) {
	return r.read(path, start, end, deliveries, "", 0, limit, recentItems)
}

// ReadPositions returns only the index, kind and timestamp of each item ReadRecent would keep.
func (r TranscriptReader) ReadPositions(path string, start int64, end *int64, deliveries map[contract.DeliverySeq]contract.TurnID, limit int) ([]TranscriptItem, int, bool, error) {
	return r.read(path, start, end, deliveries, "", 0, limit, recentPositions)
}

func (r TranscriptReader) read(path string, start int64, end *int64, deliveries map[contract.DeliverySeq]contract.TurnID, item string, skip, limit int, mode transcriptMode) ([]TranscriptItem, int, bool, error) {
	file, section, err := r.open(path, start, end)
	if err != nil || file == nil {
		return nil, 0, false, err
	}
	defer file.Close()
	return readTranscriptMode(section, deliveries, r.Steers, path, item, skip, limit, 16<<20, mode)
}
