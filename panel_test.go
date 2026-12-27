package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

// The pages are data that control-pane reads (its `check` validates them in full); here, that
// every file is JSON, and that the example modules stay off and name no real address.
func TestPanelLayer(t *testing.T) {
	if _, err := os.Stat("panel"); os.IsNotExist(err) {
		t.Skip("the image is built without panel/ (.dockerignore)")
	}
	files, _ := filepath.Glob("panel/*.json")
	for _, dir := range []string{"tabs", "modules"} {
		f, _ := filepath.Glob("panel/" + dir + "/*.json")
		if len(f) == 0 {
			t.Fatal("nothing in", dir)
		}
		files = append(files, f...)
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var v struct{ Enabled bool }
		if err := json.Unmarshal(b, &v); err != nil {
			t.Errorf("%s: %v", f, err)
		}
		if filepath.Base(filepath.Dir(f)) == "modules" {
			if v.Enabled {
				t.Errorf("%s: a module is turned on in the lab's own layer (panel.local), not here", f)
			}
			if m := regexp.MustCompile(`\d+\.\d+\.\d+\.\d+|mqtts?://|https?://`).Find(b); m != nil {
				t.Errorf("%s: has an address (%s)", f, m)
			}
		}
	}
}
