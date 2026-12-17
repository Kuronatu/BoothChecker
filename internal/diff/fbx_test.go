package diff

import (
	"reflect"
	"testing"
)

func TestSameBasenameWithNewHashIsReportedAsChanged(t *testing.T) {
	prev := map[string]string{"old_package/model.fbx": "aaaaaaaa11111111"}
	curr := map[string]string{"new_package/model.fbx": "bbbbbbbb22222222"}

	added, changed, deleted := CalculateFBXDiff(prev, curr)
	if len(added) != 0 || len(deleted) != 0 {
		t.Fatalf("expected no added/deleted, got added=%+v deleted=%+v", added, deleted)
	}
	if len(changed) != 1 || changed[0].Basename != "model.fbx" ||
		changed[0].PreviousHash != "aaaaaaaa11111111" || changed[0].CurrentHash != "bbbbbbbb22222222" {
		t.Fatalf("unexpected changed=%+v", changed)
	}

	got := BuildFBXPathList(added, changed, deleted)
	want := []PathInfo{
		{LineStr: "model.fbx", Status: StatusChanged},
		{LineStr: "    old_package/model.fbx [old aaaaaaaa] -> new_package/model.fbx [new bbbbbbbb]", Status: StatusChanged},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("pathList = %+v, want %+v", got, want)
	}
}

func TestDuplicateBasenamesKeepUnchangedEntriesOutOfDiff(t *testing.T) {
	prev := map[string]string{
		"pack_a/model.fbx": "samehash00",
		"pack_b/model.fbx": "oldhash11",
	}
	curr := map[string]string{
		"pack_a/model.fbx": "samehash00",
		"pack_c/model.fbx": "newhash22",
	}

	added, changed, deleted := CalculateFBXDiff(prev, curr)
	if len(added) != 0 || len(deleted) != 0 {
		t.Fatalf("expected no added/deleted, got added=%+v deleted=%+v", added, deleted)
	}
	wantChanged := []FBXChangedEntry{
		{
			Basename:     "model.fbx",
			PreviousHash: "oldhash11",
			CurrentHash:  "newhash22",
			PreviousPath: "pack_b/model.fbx",
			CurrentPath:  "pack_c/model.fbx",
		},
	}
	if !reflect.DeepEqual(changed, wantChanged) {
		t.Fatalf("changed = %+v, want %+v", changed, wantChanged)
	}

	got := BuildFBXPathList(added, changed, deleted)
	want := []PathInfo{
		{LineStr: "model.fbx", Status: StatusChanged},
		{LineStr: "    pack_b/model.fbx [old oldhash1] -> pack_c/model.fbx [new newhash2]", Status: StatusChanged},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("pathList = %+v, want %+v", got, want)
	}
}

func TestSameBasenameEntriesAreGroupedUnderOneParent(t *testing.T) {
	added := []FBXEntry{
		{Basename: "model.fbx", Path: "pack_a/model.fbx", Hash: "hashaaaa11"},
		{Basename: "model.fbx", Path: "pack_b/model.fbx", Hash: "hashbbbb22"},
	}

	got := BuildFBXPathList(added, nil, nil)
	want := []PathInfo{
		{LineStr: "model.fbx", Status: StatusAdded},
		{LineStr: "    pack_a/model.fbx [new hashaaaa]", Status: StatusAdded},
		{LineStr: "    pack_b/model.fbx [new hashbbbb]", Status: StatusAdded},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("pathList = %+v, want %+v", got, want)
	}
}
