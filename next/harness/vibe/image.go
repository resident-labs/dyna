package vibe

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/resident-labs/dyna/contract"
)

// Vision checks the selected model for both MCP images and prompt attachments.
// ACP advertises image blocks globally. A non-vision Vibe model can silently
// use a different model to describe an image. Require the exact selected ID
// in this single-account CLI's own catalog (3.2.0 keyed_json_cache.py). The
// account key never leaves the worker. Only the two pinned built-ins declare
// supports_images without a fetched catalog (vibe_schema.py).
func (h *Harness) Vision() bool {
	data, err := os.ReadFile(filepath.Join(h.cfg.Home, "vibe", "model_catalog_cache.json"))
	if errors.Is(err, os.ErrNotExist) {
		return h.cfg.Model.ID == "mistral-large-4-0" || h.cfg.Model.ID == "mistral-medium-3.5"
	}
	var entries map[string]struct {
		Stored  int64 `json:"stored_at_timestamp"`
		Payload struct {
			Models []struct {
				ID           string
				Capabilities struct{ Vision bool }
			}
		}
	}
	if err != nil || json.Unmarshal(data, &entries) != nil || len(entries) != 1 {
		return false
	}
	for _, entry := range entries {
		if entry.Stored <= time.Now().Add(-30*24*time.Hour).Unix() {
			return false
		}
		for _, m := range entry.Payload.Models {
			if m.ID == h.cfg.Model.ID {
				return m.Capabilities.Vision
			}
		}
	}
	return false
}

// Vibe's ACP decoder accepts eight JPEG, PNG, GIF or WebP blocks, each at
// most 10 MiB *encoded*. Use only the supplied compute paths. The frame
// marks images by content even when the filename has no image extension.
func (h *Harness) images(ctx context.Context, id contract.TurnID, inputs []contract.TurnInput) ([]map[string]any, error) {
	const maxRaw = 10 << 20 * 3 / 4
	var paths []string
	for _, input := range inputs {
		frame, _, _ := strings.Cut(input.Text, "\n")
		for _, f := range input.Files {
			if !strings.Contains(frame, f.Path+" (image/") && !strings.HasPrefix(mime.TypeByExtension(filepath.Ext(f.Path)), "image/") {
				continue
			}
			if f.Bytes > maxRaw || len(paths) >= 8 {
				return nil, errors.New("Vibe accepts up to eight images of 7.5 MiB each")
			}
			paths = append(paths, f.Path)
		}
	}
	if len(paths) == 0 {
		return nil, nil
	}
	if !h.Vision() {
		return nil, errors.New("Vibe cannot confirm image support on the selected model")
	}
	if h.cfg.ReadFiles == nil {
		return nil, errors.New("Vibe needs a compute file reader")
	}
	files, err := h.cfg.ReadFiles(ctx, id, paths)
	if err != nil {
		return nil, err
	}
	var blocks []map[string]any
	for _, path := range paths {
		data := files[path]
		if len(data) == 0 || len(data) > maxRaw {
			return nil, errors.New("Vibe image missing from compute or too large")
		}
		media := http.DetectContentType(data)
		switch media {
		case "image/jpeg", "image/png", "image/webp", "image/gif":
		default:
			return nil, errors.New("Vibe requires a JPEG, PNG, GIF or WebP image")
		}
		blocks = append(blocks, map[string]any{"type": "image", "mimeType": media, "data": base64.StdEncoding.EncodeToString(data)})
	}
	return blocks, nil
}
