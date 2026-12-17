package diff

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

const (
	StatusNothing = 0
	StatusAdded   = 1
	StatusDeleted = 2
	StatusChanged = 3
)

const DirectoryHash = "DIRECTORY"

//go:embed templates/changelog.html
var changelogHTMLTemplate string

var reTrailingStatusParen = regexp.MustCompile(`\s*\([^()]*\)$`)

// VersionFile matches the existing version/json/<order_num>.json schema.
type VersionFile struct {
	ShortList []string             `json:"short-list"`
	Files     map[string]*FileNode `json:"files"`
	NameList  []string             `json:"name-list"`
	FBXFiles  map[string]string    `json:"fbx-files"`
}

type FileNode struct {
	Hash   string               `json:"hash"`
	Files  map[string]*FileNode `json:"files,omitempty"`
	MarkAs int                  `json:"-"`
}

func NewVersionFile() *VersionFile {
	return &VersionFile{
		ShortList: []string{},
		Files:     make(map[string]*FileNode),
		NameList:  []string{},
		FBXFiles:  make(map[string]string),
	}
}

func (v *VersionFile) EnsureInitialized() {
	if v.ShortList == nil {
		v.ShortList = []string{}
	}
	if v.Files == nil {
		v.Files = make(map[string]*FileNode)
	}
	if v.NameList == nil {
		v.NameList = []string{}
	}
	if v.FBXFiles == nil {
		v.FBXFiles = make(map[string]string)
	}
}

func (v *VersionFile) Clone() *VersionFile {
	if v == nil {
		return NewVersionFile()
	}
	cp := &VersionFile{
		ShortList: append([]string{}, v.ShortList...),
		NameList:  append([]string{}, v.NameList...),
		Files:     cloneFileMap(v.Files),
		FBXFiles:  make(map[string]string, len(v.FBXFiles)),
	}
	for k, val := range v.FBXFiles {
		cp.FBXFiles[k] = val
	}
	cp.EnsureInitialized()
	return cp
}

func cloneFileMap(src map[string]*FileNode) map[string]*FileNode {
	if src == nil {
		return make(map[string]*FileNode)
	}
	dst := make(map[string]*FileNode, len(src))
	for k, node := range src {
		if node == nil {
			continue
		}
		cloned := &FileNode{
			Hash:   node.Hash,
			MarkAs: node.MarkAs,
		}
		if len(node.Files) > 0 {
			cloned.Files = cloneFileMap(node.Files)
		}
		dst[k] = cloned
	}
	return dst
}

// LoadVersionFile loads a version JSON file. Missing or corrupted files return
// a fresh VersionFile (and are created/recreated on disk unless dryRun is true).
func LoadVersionFile(path string, dryRun bool) (*VersionFile, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			vf := NewVersionFile()
			if !dryRun {
				if writeErr := SaveVersionFileAtomic(path, vf); writeErr != nil {
					return nil, false, writeErr
				}
			}
			return vf, true, nil
		}
		return nil, false, err
	}

	var vf VersionFile
	if err := json.Unmarshal(data, &vf); err != nil {
		fresh := NewVersionFile()
		if !dryRun {
			if writeErr := SaveVersionFileAtomic(path, fresh); writeErr != nil {
				return nil, true, writeErr
			}
		}
		return fresh, true, nil
	}
	vf.EnsureInitialized()
	return &vf, false, nil
}

// SaveVersionFileAtomic writes the version JSON to a temp file, fsyncs, and
// atomically renames it into place so crashes cannot truncate the baseline.
func SaveVersionFileAtomic(path string, vf *VersionFile) error {
	vf.EnsureInitialized()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	encoded, err := json.MarshalIndent(vf, "", "    ")
	if err != nil {
		return err
	}
	tmpPath := path + ".tmp"
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(encoded); err != nil {
		f.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return os.Rename(tmpPath, path)
}

// HasDownloadListChanged reports whether the sorted download ID lists differ.
func HasDownloadListChanged(localList, remoteList []string) bool {
	if len(localList) != len(remoteList) {
		return true
	}
	a := append([]string(nil), localList...)
	b := append([]string(nil), remoteList...)
	sort.Strings(a)
	sort.Strings(b)
	for i := range a {
		if a[i] != b[i] {
			return true
		}
	}
	return false
}

// MarkAll recursively marks all nodes with markAs and records previous non-directory
// hashes into prehash (hash -> filename) for rename detection.
func MarkAll(files map[string]*FileNode, markAs int, prehash map[string]string) {
	keys := sortedKeys(files)
	for _, name := range keys {
		node := files[name]
		if node == nil {
			continue
		}
		node.MarkAs = markAs
		if prehash != nil && node.Hash != "" && node.Hash != DirectoryHash {
			prehash[node.Hash] = name
		}
		if len(node.Files) > 0 {
			MarkAll(node.Files, markAs, prehash)
		}
	}
}

// UpsertNode updates or inserts a file node along currentPath (which ends with filename).
func UpsertNode(vf *VersionFile, currentPath []string, fileHash string) {
	if len(currentPath) == 0 {
		return
	}
	if vf.Files == nil {
		vf.Files = make(map[string]*FileNode)
	}
	parentMap := vf.Files
	for _, part := range currentPath[:len(currentPath)-1] {
		child, ok := parentMap[part]
		if !ok || child == nil {
			child = &FileNode{Hash: DirectoryHash, Files: make(map[string]*FileNode)}
			parentMap[part] = child
		}
		if child.Files == nil {
			child.Files = make(map[string]*FileNode)
		}
		parentMap = child.Files
	}

	filename := currentPath[len(currentPath)-1]
	existing := parentMap[filename]
	if existing == nil {
		parentMap[filename] = &FileNode{
			Hash:   fileHash,
			MarkAs: StatusAdded,
		}
		return
	}
	if existing.Hash == fileHash {
		existing.MarkAs = StatusNothing
	} else {
		existing.Hash = fileHash
		existing.MarkAs = StatusChanged
	}
}

// CleanupFiles recursively removes deleted nodes and clears transient MarkAs flags.
func CleanupFiles(files map[string]*FileNode) {
	for k, node := range files {
		if node == nil || node.MarkAs == StatusDeleted {
			delete(files, k)
			continue
		}
		node.MarkAs = StatusNothing
		if len(node.Files) > 0 {
			CleanupFiles(node.Files)
		}
	}
}

// GeneratePathInfo walks the marked file tree and produces an indented PathInfo slice.
// Files whose hash moved from a deleted entry to a differently-named added entry
// are rendered as "oldName → newName" while hiding the superseded deleted entry.
func GeneratePathInfo(files map[string]*FileNode, prehash map[string]string) []PathInfo {
	renamedHashes := collectRenamedHashes(files, prehash)
	var out []PathInfo
	generatePathInfoRecursive(files, prehash, renamedHashes, &out, 0)
	return out
}

func collectRenamedHashes(files map[string]*FileNode, prehash map[string]string) map[string]bool {
	renamed := make(map[string]bool)
	var walk func(map[string]*FileNode)
	walk = func(m map[string]*FileNode) {
		for name, node := range m {
			if node == nil {
				continue
			}
			if node.MarkAs == StatusAdded && node.Hash != "" && node.Hash != DirectoryHash {
				if oldName, ok := prehash[node.Hash]; ok && oldName != name {
					renamed[node.Hash] = true
				}
			}
			if len(node.Files) > 0 {
				walk(node.Files)
			}
		}
	}
	walk(files)
	return renamed
}

func generatePathInfoRecursive(files map[string]*FileNode, prehash map[string]string, renamedHashes map[string]bool, out *[]PathInfo, level int) {
	if len(files) == 0 {
		return
	}
	indent := strings.Repeat("    ", level)
	for _, fileName := range sortedKeys(files) {
		node := files[fileName]
		if node == nil {
			continue
		}
		status := node.MarkAs
		symbol := statusSymbol(status)

		oldName, hasOld := prehash[node.Hash]
		if status == StatusDeleted && renamedHashes[node.Hash] {
			continue
		}

		var line string
		if hasOld && status == StatusAdded && fileName != oldName {
			status = StatusNothing
			line = indent + fmt.Sprintf("%s → %s", oldName, fileName)
		} else if symbol != "" {
			line = indent + fmt.Sprintf("%s %s", fileName, symbol)
		} else {
			line = indent + fileName
		}

		*out = append(*out, PathInfo{LineStr: line, Status: status})
		if len(node.Files) > 0 {
			generatePathInfoRecursive(node.Files, prehash, renamedHashes, out, level+1)
		}
	}
}

func statusSymbol(status int) string {
	switch status {
	case StatusAdded:
		return "(Added)"
	case StatusDeleted:
		return "(Deleted)"
	case StatusChanged:
		return "(Changed)"
	default:
		return ""
	}
}

// TreeNode represents an ordered hierarchical changelog tree.
type TreeNode struct {
	Status   int
	Order    []string
	Children map[string]*TreeNode
}

func newTreeNode() *TreeNode {
	return &TreeNode{
		Children: make(map[string]*TreeNode),
	}
}

func (n *TreeNode) getOrCreateChild(key string) *TreeNode {
	if child, ok := n.Children[key]; ok {
		return child
	}
	child := newTreeNode()
	n.Children[key] = child
	n.Order = append(n.Order, key)
	return child
}

// BuildTree reconstructs a nested TreeNode from indented PathInfo entries.
func BuildTree(paths []PathInfo) *TreeNode {
	root := newTreeNode()
	var stack []string

	for _, item := range paths {
		line := strings.TrimRight(item.LineStr, " \t\r\n")
		trimmed := strings.TrimLeft(line, " ")
		indent := len(line) - len(trimmed)

		content := trimmed
		if item.Status != StatusNothing {
			content = reTrailingStatusParen.ReplaceAllString(content, "")
		}

		depth := indent / 4
		if depth < len(stack) {
			stack = stack[:depth]
		}
		stack = append(stack, content)

		node := root
		for _, part := range stack {
			node = node.getOrCreateChild(part)
		}
		node.Status = item.Status
	}

	return root
}

// TreeToHTML renders the changelog tree as nested <ul>/<li> HTML with status colors.
func TreeToHTML(tree *TreeNode) string {
	var b strings.Builder
	writeTreeHTML(&b, tree)
	return b.String()
}

func writeTreeHTML(b *strings.Builder, tree *TreeNode) {
	b.WriteString("<ul>\n")
	for _, key := range tree.Order {
		sub := tree.Children[key]
		if sub == nil {
			continue
		}
		color := "rgb(255, 255, 255)"
		statusStr := ""
		switch sub.Status {
		case StatusAdded:
			color = "rgb(125, 164, 68)"
			statusStr = " (Added)"
		case StatusDeleted:
			color = "rgb(252, 101, 89)"
			statusStr = " (Deleted)"
		case StatusChanged:
			color = "rgb(128, 161, 209)"
			statusStr = " (Changed)"
		}

		escapedKey := html.EscapeString(key)
		if len(sub.Order) > 0 {
			fmt.Fprintf(b, "<li><span style=\"color:%s\">%s%s</span>\n", color, escapedKey, statusStr)
			writeTreeHTML(b, sub)
			b.WriteString("</li>\n")
		} else {
			fmt.Fprintf(b, "<li><span style=\"color:%s\">%s%s</span></li>\n", color, escapedKey, statusStr)
		}
	}
	b.WriteString("</ul>\n")
}

// FilesList flattens only changed/added/deleted nodes into newline-delimited
// entries suitable for Gemini summarization.
func FilesList(tree *TreeNode) string {
	var b strings.Builder
	writeFilesList(&b, tree)
	return b.String()
}

func writeFilesList(b *strings.Builder, tree *TreeNode) {
	for _, key := range tree.Order {
		sub := tree.Children[key]
		if sub == nil {
			continue
		}
		if sub.Status != StatusNothing {
			if sym := statusSymbol(sub.Status); sym != "" {
				fmt.Fprintf(b, "%s %s\n", key, sym)
			} else {
				fmt.Fprintf(b, "%s\n", key)
			}
		}
		if len(sub.Order) > 0 {
			writeFilesList(b, sub)
		}
	}
}

// RenderChangelogHTML injects rendered HTML list items into the embedded template.
func RenderChangelogHTML(htmlListItems string) string {
	return strings.Replace(changelogHTMLTemplate, "{{html_list_items}}", htmlListItems, 1)
}

func sortedKeys(m map[string]*FileNode) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
