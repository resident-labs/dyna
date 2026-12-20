package visual

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/gabriel-vasile/mimetype"
	"golang.org/x/net/html"
)

const maxHTML = 25 << 20
const maxImage = 10 << 20

// ReadHTML embeds local img sources for both upload and preview. Keep all
// other markup byte-for-byte, including scripts and incomplete documents.
func ReadHTML(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	doc, err := io.ReadAll(io.LimitReader(f, maxHTML+1))
	if err != nil {
		return nil, err
	}
	if len(doc) > maxHTML {
		return nil, fmt.Errorf("%s exceeds 25 MiB", path)
	}
	dir, err := filepath.Abs(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	z := html.NewTokenizer(bytes.NewReader(doc))
	start, offset := 0, 0
	for {
		kind := z.Next()
		if kind == html.ErrorToken {
			if z.Err() != io.EOF {
				return nil, z.Err()
			}
			if start == 0 {
				return doc, nil
			}
			out.Write(doc[start:])
			return out.Bytes(), nil
		}
		pos := offset
		offset += len(z.Raw())
		if kind != html.StartTagToken && kind != html.SelfClosingTagToken {
			continue
		}
		tag := z.Token()
		if tag.Data != "img" {
			continue
		}
		for i, a := range tag.Attr {
			if a.Key != "src" {
				continue
			}
			uri, err := imageURI(dir, a.Val)
			if err != nil {
				return nil, fmt.Errorf("%s: img src %q: %w", path, a.Val, err)
			}
			if uri == "" {
				break
			}
			tag.Attr[i].Val = uri
			out.Write(doc[start:pos])
			out.WriteString(tag.String())
			start = offset
			if out.Len()+len(doc)-start > maxHTML {
				return nil, fmt.Errorf("%s exceeds 25 MiB with embedded images", path)
			}
			break
		}
	}
}

// imageURI returns an empty string for nonlocal sources. Resolve relative
// references from the document, confining symlinks and .. to the box (or to
// the document directory when running outside a box).
func imageURI(dir, raw string) (string, error) {
	src, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || src.Scheme != "" || src.Host != "" || src.Path == "" {
		return "", nil
	}
	root, name := dir, src.Path
	if filepath.IsAbs(name) {
		if !strings.HasPrefix(name, "/box/") {
			return "", nil
		}
		root, name = "/box", strings.TrimPrefix(name, "/box/")
	} else if strings.HasPrefix(dir, "/box/") {
		root, name = "/box", filepath.Join(strings.TrimPrefix(dir, "/box/"), name)
	}
	f, err := os.OpenInRoot(root, name)
	if err != nil {
		return "", err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxImage+1))
	if err != nil {
		return "", err
	}
	if len(data) > maxImage {
		return "", fmt.Errorf("image exceeds 10 MiB")
	}
	media := mimetype.Detect(data).String()
	if !strings.HasPrefix(media, "image/") {
		return "", fmt.Errorf("not an image (%s)", media)
	}
	return "data:" + media + ";base64," + base64.StdEncoding.EncodeToString(data), nil
}
