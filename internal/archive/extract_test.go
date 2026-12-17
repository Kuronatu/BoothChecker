package archive

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/transform"
)

func buildTestZip(t *testing.T, entries map[string][]byte, utf8Flag bool, encrypted bool) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)

	placeholders := make(map[string][]byte)
	idx := 0
	for name, content := range entries {
		raw := []byte(name)
		var hdrName string
		if utf8Flag {
			hdrName = name
		} else {
			ch := byte('A' + (idx % 26))
			ph := strings.Repeat(string(ch), len(raw))
			placeholders[ph] = raw
			hdrName = ph
			idx++
		}
		h := &zip.FileHeader{
			Name:   hdrName,
			Method: zip.Store,
		}
		if utf8Flag {
			h.Flags |= 0x800
		}
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatalf("CreateHeader: %v", err)
		}
		if _, err := w.Write(content); err != nil {
			t.Fatalf("Write: %v", err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("Close zip: %v", err)
	}

	data := buf.Bytes()
	for ph, raw := range placeholders {
		data = bytes.ReplaceAll(data, []byte(ph), raw)
	}
	if !utf8Flag {
		// Ensure bit 11 (0x800) is cleared on local and central headers.
		clearFlagBit(data, []byte("PK\x03\x04"), 6, 0x08, 1)
		clearFlagBit(data, []byte("PK\x01\x02"), 8, 0x08, 1)
	}
	if encrypted {
		setFlagBit(data, []byte("PK\x03\x04"), 6, 0x01)
		setFlagBit(data, []byte("PK\x01\x02"), 8, 0x01)
	}
	return data
}

func buildRawNameZip(t *testing.T, rawName []byte) string {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	ph := bytes.Repeat([]byte("Q"), len(rawName))
	w, err := zw.CreateHeader(&zip.FileHeader{Name: string(ph), Method: zip.Store})
	if err != nil {
		t.Fatalf("CreateHeader: %v", err)
	}
	_, _ = w.Write([]byte("data"))
	_ = zw.Close()

	data := bytes.ReplaceAll(buf.Bytes(), ph, rawName)
	clearFlagBit(data, []byte("PK\x03\x04"), 6, 0x08, 1)
	clearFlagBit(data, []byte("PK\x01\x02"), 8, 0x08, 1)

	p := filepath.Join(t.TempDir(), "raw.zip")
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	return p
}

func setFlagBit(data, sig []byte, offset int, mask byte) {
	pos := 0
	for {
		idx := bytes.Index(data[pos:], sig)
		if idx < 0 {
			return
		}
		abs := pos + idx
		if abs+offset < len(data) {
			data[abs+offset] |= mask
		}
		pos = abs + 4
	}
}

func clearFlagBit(data, sig []byte, offset int, mask byte, byteOffset int) {
	pos := 0
	for {
		idx := bytes.Index(data[pos:], sig)
		if idx < 0 {
			return
		}
		abs := pos + idx
		if abs+offset+byteOffset < len(data) {
			data[abs+offset+byteOffset] &^= mask
		}
		pos = abs + 4
	}
}

func encodeCP932(t *testing.T, s string) []byte {
	t.Helper()
	out, _, err := transform.Bytes(japanese.ShiftJIS.NewEncoder(), []byte(s))
	if err != nil {
		t.Fatalf("encode cp932 %q: %v", s, err)
	}
	return out
}

func TestZipNameEncodingFallback(t *testing.T) {
	t.Run("utf8 names without flag parse under shift_jis", func(t *testing.T) {
		p := buildRawNameZip(t, []byte("モデル_一覧.fbx"))
		names, err := OpenZipNames(p, "shift_jis", nil)
		if err != nil {
			t.Fatalf("OpenZipNames: %v", err)
		}
		if !reflect.DeepEqual(names, []string{"モデル_一覧.fbx"}) {
			t.Fatalf("got %v, want [モデル_一覧.fbx]", names)
		}
	})

	t.Run("keeps requested shift_jis when it works", func(t *testing.T) {
		p := buildRawNameZip(t, encodeCP932(t, "テクスチャ.png"))
		names, err := OpenZipNames(p, "shift_jis", nil)
		if err != nil {
			t.Fatalf("OpenZipNames: %v", err)
		}
		if !reflect.DeepEqual(names, []string{"テクスチャ.png"}) {
			t.Fatalf("got %v, want [テクスチャ.png]", names)
		}
	})

	t.Run("tries requested shift_jis before utf-8", func(t *testing.T) {
		raw := []byte("アイ.fbx")
		p := buildRawNameZip(t, raw)
		names, err := OpenZipNames(p, "shift_jis", nil)
		if err != nil {
			t.Fatalf("OpenZipNames: %v", err)
		}
		want, err := decodeStrictShiftJIS(raw)
		if err != nil {
			t.Fatalf("decodeStrictShiftJIS: %v", err)
		}
		if !reflect.DeepEqual(names, []string{want}) {
			t.Fatalf("got %v, want [%s]", names, want)
		}
	})

	t.Run("decodes cp932 extensions", func(t *testing.T) {
		p := buildRawNameZip(t, encodeCP932(t, "①テクスチャ.png"))
		names, err := OpenZipNames(p, "shift_jis", nil)
		if err != nil {
			t.Fatalf("OpenZipNames: %v", err)
		}
		if !reflect.DeepEqual(names, []string{"①テクスチャ.png"}) {
			t.Fatalf("got %v, want [①テクスチャ.png]", names)
		}
	})

	t.Run("survives unknown encoding name", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "a.zip")
		if err := os.WriteFile(p, buildTestZip(t, map[string][]byte{"a.txt": []byte("ok")}, true, false), 0o644); err != nil {
			t.Fatal(err)
		}
		names, err := OpenZipNames(p, "not-an-encoding", nil)
		if err != nil {
			t.Fatalf("OpenZipNames: %v", err)
		}
		if !reflect.DeepEqual(names, []string{"a.txt"}) {
			t.Fatalf("got %v, want [a.txt]", names)
		}
	})

	t.Run("encrypted zip returns error", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "enc.zip")
		if err := os.WriteFile(p, buildTestZip(t, map[string][]byte{"model.fbx": []byte("x")}, true, true), 0o644); err != nil {
			t.Fatal(err)
		}
		err := ExtractZip(p, filepath.Join(t.TempDir(), "out"), "shift_jis", nil)
		if err == nil {
			t.Fatalf("expected error for encrypted zip")
		}
	})
}

func TestExtractUnityPackage(t *testing.T) {
	tmp := t.TempDir()
	pkgPath := filepath.Join(tmp, "sample.unitypackage")

	f, err := os.Create(pkgPath)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)

	writeEntry := func(name, content string) {
		hdr := &tar.Header{
			Name: name,
			Mode: 0o644,
			Size: int64(len(content)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}

	// Put asset BEFORE pathname for guid2 to ensure order independence.
	writeEntry("guid1/pathname", "Assets/Avatar/Model.fbx\n")
	writeEntry("guid1/asset", "fbx-binary-1")
	writeEntry("guid2/asset", "prefab-data")
	writeEntry("guid2/pathname", "./Assets/Avatar/Hat.prefab\r\n")
	writeEntry("guid3/pathname", "Assets/Avatar") // directory only (no asset)

	_ = tw.Close()
	_ = gz.Close()
	_ = f.Close()

	outDir := filepath.Join(tmp, "extracted")
	if err := ExtractUnityPackage(pkgPath, outDir, tmp); err != nil {
		t.Fatalf("ExtractUnityPackage failed: %v", err)
	}

	got1, err := os.ReadFile(filepath.Join(outDir, "Assets/Avatar/Model.fbx"))
	if err != nil || string(got1) != "fbx-binary-1" {
		t.Fatalf("Model.fbx = (%q, %v)", string(got1), err)
	}
	got2, err := os.ReadFile(filepath.Join(outDir, "Assets/Avatar/Hat.prefab"))
	if err != nil || string(got2) != "prefab-data" {
		t.Fatalf("Hat.prefab = (%q, %v)", string(got2), err)
	}
}
