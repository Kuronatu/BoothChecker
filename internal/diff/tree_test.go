package diff

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVersionFileRoundTripAndLegacySchemaCompat(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "order.json")

	legacy := `{
    "short-list": ["8351763"],
    "files": {"pack.zip": {"hash": "abc", "files": {"a.txt": {"hash": "111"}}}},
    "name-list": ["KUMALY_ver1.01.zip"],
    "fbx-files": {"pack.zip/model.fbx": "d5b84125603f3a6bcc7ed2f99da0e059"}
}`
	if err := os.WriteFile(path, []byte(legacy), 0o644); err != nil {
		t.Fatal(err)
	}

	vf, created, err := LoadVersionFile(path, false)
	if err != nil || created {
		t.Fatalf("LoadVersionFile = (%v, %v)", created, err)
	}
	if len(vf.ShortList) != 1 || vf.ShortList[0] != "8351763" {
		t.Fatalf("ShortList = %v", vf.ShortList)
	}
	if vf.Files["pack.zip"].Files["a.txt"].Hash != "111" {
		t.Fatalf("nested file hash mismatch")
	}

	// MarkAs must never be serialized into JSON.
	vf.Files["pack.zip"].MarkAs = StatusChanged
	if err := SaveVersionFileAtomic(path, vf); err != nil {
		t.Fatalf("SaveVersionFileAtomic: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "mark_as") {
		t.Fatalf("mark_as leaked into saved JSON: %s", string(raw))
	}
}

func TestCorruptedVersionFileIsRecreated(t *testing.T) {
	path := filepath.Join(t.TempDir(), "broken.json")
	if err := os.WriteFile(path, []byte("{not-json"), 0o644); err != nil {
		t.Fatal(err)
	}
	vf, recreated, err := LoadVersionFile(path, false)
	if err != nil || !recreated {
		t.Fatalf("expected recreation, got recreated=%v err=%v", recreated, err)
	}
	if len(vf.ShortList) != 0 || len(vf.Files) != 0 {
		t.Fatalf("expected empty version file, got %+v", vf)
	}
}

func TestTreeDiffHTMLAndFilesList(t *testing.T) {
	vf := NewVersionFile()
	vf.Files["pack.zip"] = &FileNode{
		Hash: "oldpack",
		Files: map[string]*FileNode{
			"kept.txt":    {Hash: "h1"},
			"deleted.txt": {Hash: "h2"},
			"oldname.txt": {Hash: "h3"},
		},
	}

	prehash := make(map[string]string)
	MarkAll(vf.Files, StatusDeleted, prehash)

	UpsertNode(vf, []string{"pack.zip"}, "newpack")
	UpsertNode(vf, []string{"pack.zip", "kept.txt"}, "h1")
	UpsertNode(vf, []string{"pack.zip", "newname.txt"}, "h3")
	UpsertNode(vf, []string{"pack.zip", "added.txt"}, "h4")

	paths := GeneratePathInfo(vf.Files, prehash)
	tree := BuildTree(paths)
	htmlOut := TreeToHTML(tree)
	summaryInput := FilesList(tree)

	if !strings.Contains(htmlOut, "pack.zip (Changed)") {
		t.Errorf("missing changed pack.zip in html: %s", htmlOut)
	}
	if !strings.Contains(htmlOut, "added.txt (Added)") {
		t.Errorf("missing added.txt in html: %s", htmlOut)
	}
	if !strings.Contains(htmlOut, "deleted.txt (Deleted)") {
		t.Errorf("missing deleted.txt in html: %s", htmlOut)
	}
	if !strings.Contains(htmlOut, "oldname.txt → newname.txt") {
		t.Errorf("missing rename arrow in html: %s", htmlOut)
	}
	if strings.Contains(htmlOut, "oldname.txt (Deleted)") {
		t.Errorf("renamed file should not also appear as Deleted: %s", htmlOut)
	}

	if !strings.Contains(summaryInput, "added.txt (Added)") || !strings.Contains(summaryInput, "deleted.txt (Deleted)") {
		t.Errorf("unexpected summary input:\n%s", summaryInput)
	}
	if strings.Contains(summaryInput, "kept.txt") {
		t.Errorf("unchanged file should not appear in summary input:\n%s", summaryInput)
	}

	fullHTML := RenderChangelogHTML(htmlOut)
	if !strings.Contains(fullHTML, "<h1>Changelog</h1>") || !strings.Contains(fullHTML, "added.txt (Added)") {
		t.Errorf("RenderChangelogHTML failed")
	}

	CleanupFiles(vf.Files)
	if _, exists := vf.Files["pack.zip"].Files["deleted.txt"]; exists {
		t.Errorf("CleanupFiles did not remove deleted.txt")
	}
	if _, exists := vf.Files["pack.zip"].Files["oldname.txt"]; exists {
		t.Errorf("CleanupFiles did not remove oldname.txt")
	}
}
