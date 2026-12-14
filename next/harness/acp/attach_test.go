package acp

import (
	"slices"
	"testing"

	"github.com/resident-labs/dyna/contract"
)

func TestAttachments(t *testing.T) {
	files := map[string][]byte{"a.png": []byte("png"), "b.go": []byte("package x"), "c.pdf": []byte("pdf"), "d.bin": {0, 1}, "e.mp3": []byte("mp3"), "f.txt": {0xff, 0xfe, 0x00}}
	p := Media{Image: true, Embedded: true}
	var attachments []attachment
	for _, path := range []string{"a.png", "b.go", "c.pdf", "d.bin", "e.mp3", "f.txt"} {
		a, err := nativeAttachment(contract.TurnFile{Path: path}, p, MaxTotalBytes)
		if err != nil {
			t.Fatal(err)
		}
		if a.path != "" {
			attachments = append(attachments, a)
		}
	}
	blocks, err := AttachmentBlocks(attachments, files)
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, b := range blocks {
		kinds = append(kinds, b["type"].(string))
	}
	if !slices.Equal(kinds, []string{"image", "resource", "resource"}) || blocks[2]["resource"].(map[string]any)["blob"] != "cGRm" {
		t.Fatalf("blocks = %v", blocks)
	}
	if _, err := nativeAttachment(contract.TurnFile{Path: "big.png", Bytes: MaxImageBytes + 1}, p, MaxTotalBytes); err == nil {
		t.Fatal("an image over 10 MiB must fail")
	}
	if a, _ := nativeAttachment(contract.TurnFile{Path: "a.png"}, Media{}, MaxTotalBytes); a.path != "" {
		t.Fatal("no image capability: path only")
	}
	files["a.png"] = make([]byte, MaxImageBytes+1)
	if _, err := AttachmentBlocks(attachments, files); err == nil {
		t.Fatal("actual bytes must also fit")
	}
}
