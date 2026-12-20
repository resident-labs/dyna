// Package post prepares local files before sending an engine post.
package post

import (
	"context"
	"encoding/json"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/resident-labs/dyna/box/visual"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/tools"
)

type Upload func(context.Context, string) (contract.Attachment, error)

// Prepare uploads local attachments, embedding images in HTML files before upload.
func Prepare(ctx context.Context, in tools.PostInput, upload Upload) (contract.PostRequest, error) {
	req := contract.PostRequest{Room: in.Room, Text: in.Text, Mentions: in.Mentions, Home: in.Home, ReplyTo: in.ReplyTo, ClientID: in.ClientID, Forward: in.Forward, EndTurn: in.EndTurn}
	paths := in.Paths
	if in.HTML != "" {
		paths = append(paths, in.HTML)
	}
	if len(paths) > 16 {
		return req, fmt.Errorf("a post can carry at most 16 attachments")
	}
	for i, path := range paths {
		ext := strings.ToLower(filepath.Ext(path))
		html := ext == ".html" || ext == ".htm"
		if html || i == len(in.Paths) {
			data, err := visual.ReadHTML(path)
			if err != nil {
				return req, err
			}
			dir, err := os.MkdirTemp("", "dyna-html-")
			if err != nil {
				return req, err
			}
			defer os.RemoveAll(dir)
			path = filepath.Join(dir, filepath.Base(path))
			if !html {
				path += ".html"
			}
			if err := os.WriteFile(path, data, 0600); err != nil {
				return req, err
			}
		}
		file, err := upload(ctx, path)
		if err != nil {
			return req, err
		}
		req.Attachments = append(req.Attachments, file)
	}
	return req, nil
}

// UploadHTTP sends a local file over the caller's authenticated transport. The owner names the room; a box's socket already fixes it.
func UploadHTTP(ctx context.Context, client *http.Client, room contract.RoomID, path string) (contract.Attachment, error) {
	var attachment contract.Attachment
	file, err := os.Open(path)
	if err != nil {
		return attachment, err
	}
	defer file.Close()
	name := filepath.Base(path)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://dyna/v1/files?name="+url.QueryEscape(name)+"&room="+url.QueryEscape(string(room)), file)
	if err != nil {
		return attachment, err
	}
	media := mime.TypeByExtension(filepath.Ext(name))
	if media == "" {
		media = "application/octet-stream"
	}
	req.Header.Set("Content-Type", media)
	resp, err := client.Do(req)
	if err != nil {
		return attachment, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return attachment, fmt.Errorf("upload %s: %s: %s", name, resp.Status, contract.ReadError(resp.Body).Message)
	}
	err = json.NewDecoder(resp.Body).Decode(&attachment)
	return attachment, err
}
