package main

import (
	"os"
	"path/filepath"
	"testing"

	"charm.land/glow/v3/ui"
	"github.com/caarlos0/env/v11"
)

func TestGlowFlags(t *testing.T) {
	tt := []struct {
		args  []string
		check func() bool
	}{
		{
			args: []string{"-p"},
			check: func() bool {
				return pager
			},
		},
		{
			args: []string{"-s", "light"},
			check: func() bool {
				return style == "light"
			},
		},
		{
			args: []string{"-w", "40"},
			check: func() bool {
				return width == 40
			},
		},
	}

	for _, v := range tt {
		err := rootCmd.ParseFlags(v.args)
		if err != nil {
			t.Fatal(err)
		}
		if !v.check() {
			t.Errorf("Parsing flag failed: %s", v.args)
		}
	}
}

// TestLoadRemoteImagesEnv checks the environment variable that enables
// loading remote images.
func TestLoadRemoteImagesEnv(t *testing.T) {
	t.Setenv("GLOW_LOAD_REMOTE_IMAGES", "false")
	cfg, err := env.ParseAs[ui.Config]()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.LoadRemoteImages {
		t.Error("expected remote image loading to be disabled by default")
	}

	t.Setenv("GLOW_LOAD_REMOTE_IMAGES", "true")
	cfg, err = env.ParseAs[ui.Config]()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.LoadRemoteImages {
		t.Error("expected GLOW_LOAD_REMOTE_IMAGES to enable remote image loading")
	}
}

func TestValidateStyle(t *testing.T) {
	tt := []struct {
		name      string
		in        string
		wantStyle string
		wantErr   bool
	}{
		{name: "auto passes through", in: "auto", wantStyle: "auto"},
		{name: "named built-in passes through", in: "dark", wantStyle: "dark"},
		{name: "missing style file falls back to auto", in: "/nonexistent/path/to/style.json", wantStyle: "auto"},
	}

	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			got, err := validateStyle(tc.in)
			if (err != nil) != tc.wantErr {
				t.Fatalf("validateStyle(%q) error = %v, wantErr %v", tc.in, err, tc.wantErr)
			}
			if got != tc.wantStyle {
				t.Errorf("validateStyle(%q) = %q, want %q", tc.in, got, tc.wantStyle)
			}
		})
	}
}

// The renderer reads the style file by the returned path, so an unexpanded
// $VAR or ~/ path would fail there even though the file exists.
func TestValidateStyleReturnsExpandedPath(t *testing.T) {
	dir := t.TempDir()
	want := filepath.Join(dir, "style.json")
	if err := os.WriteFile(want, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GLOW_TEST_STYLE_DIR", dir)

	got, err := validateStyle("$GLOW_TEST_STYLE_DIR/style.json")
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("validateStyle returned %q, want %q", got, want)
	}
}
