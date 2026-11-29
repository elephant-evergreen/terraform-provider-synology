package dsm

import (
	"encoding/json"
	"testing"
)

func TestShareMutationArgsIncludeVolume(t *testing.T) {
	share := Share{Name: "share", Volume: "/volume1", Description: "desc", RecycleBin: true}
	args := shareMutationArgs(share)
	var info map[string]any
	if err := json.Unmarshal([]byte(args.Get("shareinfo")), &info); err != nil {
		t.Fatal(err)
	}
	if info["vol_path"] != "/volume1" {
		t.Fatalf("vol_path = %v, want /volume1", info["vol_path"])
	}
}

func TestShareMutationArgsOmitUnknownVolume(t *testing.T) {
	args := shareMutationArgs(Share{Name: "share"})
	var info map[string]any
	if err := json.Unmarshal([]byte(args.Get("shareinfo")), &info); err != nil {
		t.Fatal(err)
	}
	if _, ok := info["vol_path"]; ok {
		t.Fatal("vol_path must be omitted when the volume is unknown")
	}
}
