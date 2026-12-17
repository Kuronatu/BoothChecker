package archive

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/ianaindex"
	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/transform"
)

type ArchiveType int

const (
	TypeNormal ArchiveType = iota
	TypeZip
	TypeUnityPackage
)

func DetectType(filePath string) ArchiveType {
	lower := strings.ToLower(filePath)
	switch {
	case strings.HasSuffix(lower, ".zip"):
		return TypeZip
	case strings.HasSuffix(lower, ".unitypackage"):
		return TypeUnityPackage
	default:
		return TypeNormal
	}
}

// CalcFileMD5 streams a file to compute its lowercase hex MD5 digest.
func CalcFileMD5(filePath string) (string, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return "", err
	}
	defer f.Close()

	h := md5.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// OpenZipNames opens a ZIP archive and resolves every entry name using the
// fallback chain: requested encoding -> utf-8 -> cp932 -> cp437.
// Entries with the ZIP UTF-8 flag (bit 11, 0x800) always keep their UTF-8 name.
func OpenZipNames(zipPath, requestedEncoding string, logger *slog.Logger) ([]string, error) {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	return decodeZipFileNames(zr.File, requestedEncoding, logger), nil
}

// ExtractZip extracts a ZIP archive to outputDir using the encoding fallback
// chain for non-UTF-8 entry names. Encrypted entries return an error.
func ExtractZip(zipPath, outputDir, requestedEncoding string, logger *slog.Logger) error {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return fmt.Errorf("open zip %q: %w", zipPath, err)
	}
	defer zr.Close()

	names := decodeZipFileNames(zr.File, requestedEncoding, logger)
	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		return err
	}

	cleanRoot := filepath.Clean(outputDir)

	for i, f := range zr.File {
		if f.Flags&0x1 != 0 {
			return fmt.Errorf("encrypted zip entry is not supported: %s", names[i])
		}

		entryName := strings.ReplaceAll(names[i], "\\", "/")
		isDir := f.FileInfo().IsDir() || strings.HasSuffix(entryName, "/")
		relPath, err := sanitizeExtractRelPath(entryName)
		if err != nil {
			return fmt.Errorf("invalid zip entry path %q: %w", entryName, err)
		}
		if relPath == "" {
			continue
		}

		targetPath := filepath.Join(cleanRoot, relPath)
		if !isWithinDir(cleanRoot, targetPath) {
			return fmt.Errorf("zip entry escapes target directory: %q", entryName)
		}

		if isDir {
			if err := os.MkdirAll(targetPath, 0o755); err != nil {
				return err
			}
			continue
		}

		if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
			return err
		}

		rc, err := f.Open()
		if err != nil {
			return fmt.Errorf("open zip entry %q: %w", entryName, err)
		}

		outFile, err := os.OpenFile(targetPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			rc.Close()
			return err
		}
		_, copyErr := io.Copy(outFile, rc)
		closeErr := outFile.Close()
		rcCloseErr := rc.Close()

		if copyErr != nil {
			return fmt.Errorf("extract zip entry %q: %w", entryName, copyErr)
		}
		if closeErr != nil {
			return closeErr
		}
		if rcCloseErr != nil {
			return rcCloseErr
		}
	}

	return nil
}

// ExtractUnityPackage extracts a .unitypackage (gzipped tar of <guid>/pathname
// and <guid>/asset entries) into outputDir.
func ExtractUnityPackage(pkgPath, outputDir, tempDir string) error {
	f, err := os.Open(pkgPath)
	if err != nil {
		return fmt.Errorf("open unitypackage %q: %w", pkgPath, err)
	}
	defer f.Close()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("read gzip header of %q: %w", pkgPath, err)
	}
	defer gz.Close()

	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		return err
	}

	stagingDir, err := os.MkdirTemp(tempDir, "upkg_stage_*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stagingDir)

	tr := tar.NewReader(gz)
	pathnames := make(map[string]string)
	stagedAssets := make(map[string]string)

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read tar entry in %q: %w", pkgPath, err)
		}
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA {
			continue
		}

		cleanName := path.Clean(strings.ReplaceAll(hdr.Name, "\\", "/"))
		cleanName = strings.TrimPrefix(cleanName, "./")
		parts := strings.Split(cleanName, "/")
		if len(parts) != 2 {
			continue
		}
		guid, entry := parts[0], parts[1]
		if guid == "" || guid == "." || guid == ".." {
			continue
		}

		switch entry {
		case "pathname":
			data, err := io.ReadAll(io.LimitReader(tr, 64*1024))
			if err != nil {
				return fmt.Errorf("read pathname for %s: %w", guid, err)
			}
			line := string(data)
			if idx := strings.IndexAny(line, "\r\n"); idx >= 0 {
				line = line[:idx]
			}
			line = strings.TrimSpace(line)
			if line != "" {
				pathnames[guid] = line
			}
		case "asset":
			stagePath := filepath.Join(stagingDir, guid)
			out, err := os.OpenFile(stagePath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(out, tr)
			closeErr := out.Close()
			if copyErr != nil {
				return fmt.Errorf("stage asset %s: %w", guid, copyErr)
			}
			if closeErr != nil {
				return closeErr
			}
			stagedAssets[guid] = stagePath
		}
	}

	cleanRoot := filepath.Clean(outputDir)
	for guid, stagePath := range stagedAssets {
		rawPath, ok := pathnames[guid]
		if !ok || rawPath == "" {
			continue
		}
		relPath, err := sanitizeExtractRelPath(strings.ReplaceAll(rawPath, "\\", "/"))
		if err != nil {
			return fmt.Errorf("invalid unitypackage asset path %q: %w", rawPath, err)
		}
		if relPath == "" {
			continue
		}
		targetPath := filepath.Join(cleanRoot, relPath)
		if !isWithinDir(cleanRoot, targetPath) {
			return fmt.Errorf("unitypackage asset escapes target directory: %q", rawPath)
		}
		if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
			return err
		}
		if err := moveFile(stagePath, targetPath); err != nil {
			return err
		}
	}

	return nil
}

// decodeZipFileNames decodes all ZIP entry names consistently using the first
// candidate encoding that strictly decodes every non-UTF8-flagged entry name.
func decodeZipFileNames(files []*zip.File, requestedEncoding string, logger *slog.Logger) []string {
	candidates := []string{requestedEncoding, "utf-8", "cp932", "cp437"}

	for _, cand := range candidates {
		decoded, err := tryDecodeAllZipNames(files, cand)
		if err == nil {
			return decoded
		}
		if logger != nil && cand != "cp437" {
			logger.Warn(fmt.Sprintf("zip 파일명을 %s(으)로 해석하지 못했습니다: %v", cand, err))
		}
	}

	// Unreachable because cp437 maps every byte, kept as a safe fallback.
	out := make([]string, len(files))
	for i, f := range files {
		out[i] = f.Name
	}
	return out
}

func tryDecodeAllZipNames(files []*zip.File, encName string) ([]string, error) {
	dec, err := resolveStrictDecoder(encName)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(files))
	for i, f := range files {
		// Bit 11 (0x800) indicates the ZIP entry name is explicitly UTF-8.
		if f.Flags&0x800 != 0 {
			out[i] = f.Name
			continue
		}
		name, err := dec([]byte(f.Name))
		if err != nil {
			return nil, err
		}
		out[i] = name
	}
	return out, nil
}

type strictDecodeFunc func([]byte) (string, error)

func resolveStrictDecoder(name string) (strictDecodeFunc, error) {
	norm := strings.ToLower(strings.TrimSpace(name))
	norm = strings.ReplaceAll(norm, "_", "-")
	switch norm {
	case "":
		return nil, errors.New("empty encoding name")
	case "utf-8", "utf8":
		return func(b []byte) (string, error) {
			if !utf8.Valid(b) {
				return "", errors.New("invalid utf-8 sequence")
			}
			return string(b), nil
		}, nil
	case "shift-jis", "shiftjis", "sjis", "s-jis":
		// Match Python's strict shift_jis (JIS X 0208) before falling back to
		// utf-8 and then cp932, so Windows cp932 extensions don't shadow valid
		// UTF-8 bytes while preserving existing shift_jis interpretations.
		return decodeStrictShiftJIS, nil
	case "cp932", "ms932", "windows-31j", "cs-windows-31j":
		return decodeWithXText(japanese.ShiftJIS), nil
	case "cp437", "ibm437", "437":
		return decodeWithXText(charmap.CodePage437), nil
	}

	enc, err := ianaindex.IANA.Encoding(norm)
	if err != nil || enc == nil {
		enc, err = ianaindex.MIB.Encoding(norm)
	}
	if err != nil || enc == nil {
		return nil, fmt.Errorf("unknown encoding: %s", name)
	}
	return decodeWithXText(enc), nil
}

// decodeStrictShiftJIS rejects CP932-only extension lead bytes (0x87, 0xED..0xEE,
// 0xFA..0xFC) so that fallback order matches Python's shift_jis -> utf-8 -> cp932.
func decodeStrictShiftJIS(raw []byte) (string, error) {
	for i := 0; i < len(raw); {
		b := raw[i]
		switch {
		case b <= 0x7F:
			i++
		case b >= 0xA1 && b <= 0xDF:
			i++
		case (b >= 0x81 && b <= 0x9F) || (b >= 0xE0 && b <= 0xFC):
			// Reject CP932-only vendor extension lead bytes under strict shift_jis.
			if b == 0x87 || b == 0xED || b == 0xEE || b >= 0xFA {
				return "", fmt.Errorf("non-JIS-X-0208 lead byte 0x%02x", b)
			}
			if i+1 >= len(raw) {
				return "", errors.New("truncated shift_jis sequence")
			}
			b2 := raw[i+1]
			if b2 < 0x40 || b2 == 0x7F || b2 > 0xFC {
				return "", fmt.Errorf("invalid shift_jis trail byte 0x%02x", b2)
			}
			i += 2
		default:
			return "", fmt.Errorf("invalid shift_jis byte 0x%02x", b)
		}
	}
	return decodeWithXText(japanese.ShiftJIS)(raw)
}

func decodeWithXText(enc encoding.Encoding) strictDecodeFunc {
	return func(raw []byte) (string, error) {
		out, _, err := transform.Bytes(enc.NewDecoder(), raw)
		if err != nil {
			return "", err
		}
		s := string(out)
		if strings.ContainsRune(s, utf8.RuneError) {
			return "", errors.New("encoding produced replacement character")
		}
		return s, nil
	}
}

func sanitizeExtractRelPath(raw string) (string, error) {
	cleaned := path.Clean("/" + raw)
	cleaned = strings.TrimPrefix(cleaned, "/")
	if cleaned == "" || cleaned == "." {
		return "", nil
	}
	parts := strings.Split(cleaned, "/")
	for _, p := range parts {
		if p == ".." {
			return "", errors.New("path traversal detected")
		}
	}
	return filepath.FromSlash(cleaned), nil
}

func isWithinDir(baseDir, targetPath string) bool {
	rel, err := filepath.Rel(baseDir, targetPath)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func moveFile(src, dst string) error {
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Remove(src)
}
