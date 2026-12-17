package diff

import (
	"fmt"
	"path"
	"sort"
	"strings"
)

type FBXEntry struct {
	Path     string
	Basename string
	Hash     string
}

type FBXChangedEntry struct {
	Basename     string
	PreviousHash string
	CurrentHash  string
	PreviousPath string
	CurrentPath  string
}

type PathInfo struct {
	LineStr string
	Status  int
}

func normalizeFBXEntries(records map[string]string) []FBXEntry {
	keys := make([]string, 0, len(records))
	for k := range records {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	entries := make([]FBXEntry, 0, len(keys))
	for _, p := range keys {
		entries = append(entries, FBXEntry{
			Path:     p,
			Basename: path.Base(strings.ReplaceAll(p, "\\", "/")),
			Hash:     records[p],
		})
	}
	return entries
}

type nameHashKey struct {
	basename string
	hash     string
}

func removeExactNameHashMatches(prevEntries, currEntries []FBXEntry) ([]FBXEntry, []FBXEntry) {
	prevByKey := make(map[nameHashKey][]FBXEntry)
	currByKey := make(map[nameHashKey][]FBXEntry)
	keySet := make(map[nameHashKey]struct{})

	for _, e := range prevEntries {
		k := nameHashKey{basename: e.Basename, hash: e.Hash}
		prevByKey[k] = append(prevByKey[k], e)
		keySet[k] = struct{}{}
	}
	for _, e := range currEntries {
		k := nameHashKey{basename: e.Basename, hash: e.Hash}
		currByKey[k] = append(currByKey[k], e)
		keySet[k] = struct{}{}
	}

	keys := make([]nameHashKey, 0, len(keySet))
	for k := range keySet {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].basename != keys[j].basename {
			return keys[i].basename < keys[j].basename
		}
		return keys[i].hash < keys[j].hash
	})

	var remPrev, remCurr []FBXEntry
	for _, k := range keys {
		pList := prevByKey[k]
		cList := currByKey[k]
		shared := len(pList)
		if len(cList) < shared {
			shared = len(cList)
		}
		remPrev = append(remPrev, pList[shared:]...)
		remCurr = append(remCurr, cList[shared:]...)
	}
	return remPrev, remCurr
}

func CalculateFBXDiff(previousFBX, currentFBX map[string]string) (added []FBXEntry, changed []FBXChangedEntry, deleted []FBXEntry) {
	prevEntries := normalizeFBXEntries(previousFBX)
	currEntries := normalizeFBXEntries(currentFBX)

	remPrev, remCurr := removeExactNameHashMatches(prevEntries, currEntries)

	prevByName := make(map[string][]FBXEntry)
	currByName := make(map[string][]FBXEntry)
	nameSet := make(map[string]struct{})

	for _, e := range remPrev {
		prevByName[e.Basename] = append(prevByName[e.Basename], e)
		nameSet[e.Basename] = struct{}{}
	}
	for _, e := range remCurr {
		currByName[e.Basename] = append(currByName[e.Basename], e)
		nameSet[e.Basename] = struct{}{}
	}

	names := make([]string, 0, len(nameSet))
	for n := range nameSet {
		names = append(names, n)
	}
	sort.Strings(names)

	for _, name := range names {
		pList := prevByName[name]
		cList := currByName[name]
		sort.Slice(pList, func(i, j int) bool {
			if pList[i].Hash != pList[j].Hash {
				return pList[i].Hash < pList[j].Hash
			}
			return pList[i].Path < pList[j].Path
		})
		sort.Slice(cList, func(i, j int) bool {
			if cList[i].Hash != cList[j].Hash {
				return cList[i].Hash < cList[j].Hash
			}
			return cList[i].Path < cList[j].Path
		})

		shared := len(pList)
		if len(cList) < shared {
			shared = len(cList)
		}
		for i := 0; i < shared; i++ {
			changed = append(changed, FBXChangedEntry{
				Basename:     name,
				PreviousHash: pList[i].Hash,
				CurrentHash:  cList[i].Hash,
				PreviousPath: pList[i].Path,
				CurrentPath:  cList[i].Path,
			})
		}
		deleted = append(deleted, pList[shared:]...)
		added = append(added, cList[shared:]...)
	}

	return added, changed, deleted
}

func shortHash(h string) string {
	if len(h) <= 8 {
		return h
	}
	return h[:8]
}

func groupStatus(items []PathInfo) int {
	unique := make(map[int]struct{})
	for _, it := range items {
		if it.Status != StatusNothing {
			unique[it.Status] = struct{}{}
		}
	}
	if len(unique) == 0 {
		return StatusNothing
	}
	if len(unique) == 1 {
		for s := range unique {
			return s
		}
	}
	return StatusChanged
}

func formatAddedDetail(e FBXEntry) string {
	return fmt.Sprintf("%s [new %s]", e.Path, shortHash(e.Hash))
}

func formatDeletedDetail(e FBXEntry) string {
	return fmt.Sprintf("%s [old %s]", e.Path, shortHash(e.Hash))
}

func formatChangedDetail(e FBXChangedEntry) string {
	if e.PreviousPath == e.CurrentPath {
		return fmt.Sprintf("%s [%s -> %s]", e.CurrentPath, shortHash(e.PreviousHash), shortHash(e.CurrentHash))
	}
	return fmt.Sprintf("%s [old %s] -> %s [new %s]",
		e.PreviousPath, shortHash(e.PreviousHash),
		e.CurrentPath, shortHash(e.CurrentHash),
	)
}

func BuildFBXPathList(added []FBXEntry, changed []FBXChangedEntry, deleted []FBXEntry) []PathInfo {
	groups := make(map[string][]PathInfo)

	sortedChanged := make([]FBXChangedEntry, len(changed))
	copy(sortedChanged, changed)
	sort.Slice(sortedChanged, func(i, j int) bool {
		if sortedChanged[i].Basename != sortedChanged[j].Basename {
			return sortedChanged[i].Basename < sortedChanged[j].Basename
		}
		if sortedChanged[i].CurrentPath != sortedChanged[j].CurrentPath {
			return sortedChanged[i].CurrentPath < sortedChanged[j].CurrentPath
		}
		return sortedChanged[i].PreviousPath < sortedChanged[j].PreviousPath
	})
	for _, e := range sortedChanged {
		groups[e.Basename] = append(groups[e.Basename], PathInfo{
			LineStr: "    " + formatChangedDetail(e),
			Status:  StatusChanged,
		})
	}

	sortedAdded := make([]FBXEntry, len(added))
	copy(sortedAdded, added)
	sort.Slice(sortedAdded, func(i, j int) bool {
		if sortedAdded[i].Basename != sortedAdded[j].Basename {
			return sortedAdded[i].Basename < sortedAdded[j].Basename
		}
		return sortedAdded[i].Path < sortedAdded[j].Path
	})
	for _, e := range sortedAdded {
		groups[e.Basename] = append(groups[e.Basename], PathInfo{
			LineStr: "    " + formatAddedDetail(e),
			Status:  StatusAdded,
		})
	}

	sortedDeleted := make([]FBXEntry, len(deleted))
	copy(sortedDeleted, deleted)
	sort.Slice(sortedDeleted, func(i, j int) bool {
		if sortedDeleted[i].Basename != sortedDeleted[j].Basename {
			return sortedDeleted[i].Basename < sortedDeleted[j].Basename
		}
		return sortedDeleted[i].Path < sortedDeleted[j].Path
	})
	for _, e := range sortedDeleted {
		groups[e.Basename] = append(groups[e.Basename], PathInfo{
			LineStr: "    " + formatDeletedDetail(e),
			Status:  StatusDeleted,
		})
	}

	basenames := make([]string, 0, len(groups))
	for b := range groups {
		basenames = append(basenames, b)
	}
	sort.Strings(basenames)

	var pathList []PathInfo
	for _, b := range basenames {
		children := groups[b]
		pathList = append(pathList, PathInfo{
			LineStr: b,
			Status:  groupStatus(children),
		})
		pathList = append(pathList, children...)
	}
	return pathList
}
