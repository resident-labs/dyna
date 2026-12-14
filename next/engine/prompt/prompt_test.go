package prompt

import (
	"crypto/sha256"
	_ "embed"
	"fmt"
	"strings"
	"testing"
)

//go:embed testdata/core.txt
var approvedCore string

func TestCoreMatchesApprovedText(t *testing.T) {
	base := strings.TrimSuffix(codex, "\n")
	if fmt.Sprintf("%x", sha256.Sum256([]byte(base))) != "e1380a4b1b1a7695c3a3d40b9509a2e1ee0415d67c9ed89bdfb2caa6ec05aac7" {
		t.Fatal("Codex regular and persistent instructions differ from the approved catalog text")
	}
	want := base + "\n\n" + strings.TrimSuffix(approvedCore, "\n")
	if Core != want {
		t.Fatalf("Core does not match the approved text:\ngot:\n%s\nwant:\n%s", Core, want)
	}
}
