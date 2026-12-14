package acp

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"mime"
	"path/filepath"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/resident-labs/dyna/contract"
)

// Attachment limits are T3's (ACPS:336-539; PROVIDER_SEND_TURN_MAX_IMAGE_BYTES and _FILE_BYTES).
const (
	MaxImageBytes = 10 << 20
	maxAudioBytes = 20 << 20
	maxTextBytes  = 1 << 20
	MaxTotalBytes = 50 << 20
)

var (
	imageTypes = map[string]bool{"image/bmp": true, "image/jpeg": true, "image/png": true, "image/webp": true}
	audioTypes = map[string]bool{"audio/aac": true, "audio/flac": true, "audio/mp3": true, "audio/mpeg": true, "audio/mp4": true, "audio/m4a": true,
		"audio/x-m4a": true, "audio/ogg": true, "audio/wav": true, "audio/x-wav": true, "audio/webm": true}
	textTypes = map[string]bool{"application/json": true, "application/ld+json": true, "application/javascript": true, "application/typescript": true,
		"application/xml": true, "application/yaml": true, "application/x-yaml": true, "application/x-sh": true}
	textExtensions = map[string]bool{".txt": true, ".md": true, ".mdx": true, ".json": true, ".jsonl": true, ".yaml": true, ".yml": true, ".toml": true,
		".xml": true, ".csv": true, ".tsv": true, ".js": true, ".jsx": true, ".mjs": true, ".cjs": true, ".ts": true, ".tsx": true, ".html": true,
		".css": true, ".scss": true, ".less": true, ".py": true, ".rs": true, ".go": true, ".java": true, ".kt": true, ".swift": true, ".c": true,
		".h": true, ".cc": true, ".cpp": true, ".hpp": true, ".cs": true, ".rb": true, ".php": true, ".sh": true, ".bash": true, ".zsh": true,
		".sql": true, ".graphql": true, ".svelte": true, ".vue": true, ".log": true, ".diff": true, ".patch": true, ".ini": true, ".conf": true}
	// extra covers types the system's mime table may lack.
	extraTypes = map[string]string{".bmp": "image/bmp", ".webp": "image/webp", ".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg",
		".pdf": "application/pdf", ".m4a": "audio/m4a", ".flac": "audio/flac", ".wav": "audio/wav", ".mp3": "audio/mpeg", ".ogg": "audio/ogg", ".aac": "audio/aac"}
)

type attachment struct {
	path, mimeType string
	limit          int64
}

// nativeAttachment skips unsupported and path-only files before fetching any
// bytes. An over-limit image is a turn error, as in T3 (ACPS:413-539).
func nativeAttachment(f contract.TurnFile, p Media, remaining int64) (attachment, error) {
	ext := strings.ToLower(filepath.Ext(f.Path))
	mt := extraTypes[ext]
	if mt == "" {
		mt, _, _ = strings.Cut(mime.TypeByExtension(ext), ";")
	}
	a := attachment{path: f.Path, mimeType: mt}
	switch {
	case imageTypes[mt] && p.Image:
		a.limit = MaxImageBytes
	case audioTypes[mt] && p.Audio:
		a.limit = maxAudioBytes
	case mt == "application/pdf" && p.Embedded:
		a.limit = MaxTotalBytes
	case p.Embedded && (strings.HasPrefix(mt, "text/") || textTypes[mt] || textExtensions[ext]):
		a.limit = maxTextBytes
		if mt == "" {
			a.mimeType = "text/plain"
		}
	default:
		return attachment{}, nil
	}
	if f.Bytes > a.limit || f.Bytes > remaining {
		return attachment{}, a.tooLarge()
	}
	return a, nil
}

func (a attachment) tooLarge() error {
	if imageTypes[a.mimeType] {
		return fmt.Errorf("image %q is too large: ACP accepts images up to 10 MiB and 50 MiB of native attachments per message", filepath.Base(a.path))
	}
	return nil // stays path-only
}

// AttachmentBlocks uses the bytes returned by compute, not a provider-local
// path. The URI labels the embedded resource; even a PDF is sent inline, not
// as a resource_link that would need a second, unscoped filesystem read.
func AttachmentBlocks(attachments []attachment, files map[string][]byte) ([]map[string]any, error) {
	var blocks []map[string]any
	remaining := int64(MaxTotalBytes)
	for _, a := range attachments {
		data, ok := files[a.path]
		if !ok {
			continue // the frame says the upload could not be fetched
		}
		size := int64(len(data))
		if size > a.limit || size > remaining {
			if err := a.tooLarge(); err != nil {
				return nil, err
			}
			continue
		}
		switch {
		case imageTypes[a.mimeType]:
			blocks = append(blocks, ImageBlock(a.mimeType, base64.StdEncoding.EncodeToString(data)))
		case audioTypes[a.mimeType]:
			blocks = append(blocks, map[string]any{"type": "audio", "data": base64.StdEncoding.EncodeToString(data), "mimeType": a.mimeType})
		default:
			resource := map[string]any{"uri": "file://" + filepath.ToSlash(a.path), "mimeType": a.mimeType}
			if a.mimeType == "application/pdf" {
				resource["blob"] = base64.StdEncoding.EncodeToString(data)
			} else {
				decoded, ok := decodeText(data)
				if !ok {
					continue
				}
				resource["text"] = decoded
			}
			blocks = append(blocks, map[string]any{"type": "resource", "resource": resource})
		}
		remaining -= size
	}
	return blocks, nil
}

func ImageBlock(mimeType, data string) map[string]any {
	return map[string]any{"type": "image", "data": data, "mimeType": mimeType}
}

// decodeText reads UTF-8, or UTF-16 with a byte order mark; a NUL byte or invalid text is binary.
func decodeText(data []byte) (string, bool) {
	var s string
	switch {
	case bytes.HasPrefix(data, []byte{0xff, 0xfe}), bytes.HasPrefix(data, []byte{0xfe, 0xff}):
		order := binary.ByteOrder(binary.LittleEndian)
		if data[0] == 0xfe {
			order = binary.BigEndian
		}
		body := data[2:]
		if len(body)%2 != 0 {
			return "", false
		}
		units := make([]uint16, len(body)/2)
		for i := range units {
			units[i] = order.Uint16(body[2*i:])
		}
		s = string(utf16.Decode(units))
	case utf8.Valid(data):
		s = string(data)
	default:
		return "", false
	}
	return s, !strings.ContainsRune(s, 0)
}

type Media struct{ Image, Audio, Embedded bool }

func IsImage(mimeType string) bool { return imageTypes[mimeType] }

// Attachments adds only supported files to a bounded compute read.
func Attachments(inputs []contract.TurnInput, paths []string, p Media) ([]attachment, []string, error) {
	var attachments []attachment
	remaining := int64(MaxTotalBytes)
	for _, input := range inputs {
		for _, file := range input.Files {
			a, err := nativeAttachment(file, p, remaining)
			if err != nil {
				return nil, nil, err
			}
			if a.path != "" {
				paths = append(paths, file.Path)
				attachments = append(attachments, a)
				remaining -= file.Bytes
			}
		}
	}
	return attachments, paths, nil
}
