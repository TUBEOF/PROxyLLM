package webui

// A custom provider's card mark may be an uploaded raster image. The proxy
// accepts PNG, JPEG and WebP up to 200 KiB, decides the format from the bytes
// (never the file name) and stores the image in the server's data directory.
// SVG and GIF are refused, as is anything above the cap; the provider row
// carries the stored file name and the authenticated route serves the bytes
// back.

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

// maxLogoBytes is the documented upload cap, restated here from the spec
// rather than read from the implementation.
const maxLogoBytes = 200 << 10

func encodeTestPNG(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func encodeTestJPEG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 1, 1))
	img.Set(0, 0, color.RGBA{R: 0x20, G: 0x80, B: 0x40, A: 0xff})
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	return buf.Bytes()
}

// testWebP is a one-pixel VP8 image, the smallest valid file the format
// allows.
func testWebP(t *testing.T) []byte {
	t.Helper()
	data, err := base64.StdEncoding.DecodeString("UklGRiQAAABXRUJQVlA4IBgAAAAwAQCdASoBAAEAAwA0JaQAA3AA/vuUAAA=")
	if err != nil {
		t.Fatalf("decode webp fixture: %v", err)
	}
	return data
}

func logoFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read logos dir: %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func TestProviderLogo_AcceptsRasterImagesAndRefusesOthers(t *testing.T) {
	e := newAdminEnv(t)
	s := e.bootstrap(t, "admin")
	ctx := context.Background()

	w := e.authedCall(t, http.MethodPost, "/api/admin/custom-providers",
		`{"name":"Logo Provider","endpoint":"https://api.openai.com/v1","tag":"logo-provider"}`, s)
	assertStatus(t, w, http.StatusOK, "create custom provider")
	var created struct {
		Provider struct {
			ID string `json:"id"`
		} `json:"provider"`
	}
	decodeJSON(t, w, &created)
	id := created.Provider.ID
	if id == "" {
		t.Fatal("create custom provider: server minted no id")
	}
	logoPath := "/api/admin/custom-providers/" + id + "/logo"
	logosDir := filepath.Join(e.st.DataDir(), "logos")

	// Without an image the route has nothing to serve; the console falls back
	// to its default mark.
	w = e.authedCall(t, http.MethodGet, logoPath, "", s)
	assertStatus(t, w, http.StatusNotFound, "logo before upload")

	accepted := []struct {
		name        string
		data        []byte
		ext         string
		contentType string
	}{
		{"png", encodeTestPNG(t), ".png", "image/png"},
		{"jpeg", encodeTestJPEG(t), ".jpg", "image/jpeg"},
		{"webp", testWebP(t), ".webp", "image/webp"},
	}
	var previous string
	for _, tc := range accepted {
		body := fmt.Sprintf(`{"data":%q}`, base64.StdEncoding.EncodeToString(tc.data))
		w := e.authedCall(t, http.MethodPost, logoPath, body, s)
		assertStatus(t, w, http.StatusOK, "upload "+tc.name)
		var resp struct {
			LogoImage string `json:"logo_image"`
		}
		decodeJSON(t, w, &resp)

		// The image lands in the data directory under a server-chosen name
		// whose extension matches the detected format.
		stored := filepath.Join(logosDir, resp.LogoImage)
		if filepath.Dir(stored) != logosDir {
			t.Fatalf("%s logo: stored outside the logos dir: %q", tc.name, stored)
		}
		if ext := filepath.Ext(stored); ext != tc.ext {
			t.Errorf("%s logo: stored extension %q, want %q", tc.name, ext, tc.ext)
		}
		// #nosec G304 -- stored is a t.TempDir() path this test built.
		onDisk, err := os.ReadFile(stored)
		if err != nil {
			t.Fatalf("%s logo: read stored image: %v", tc.name, err)
		}
		if !bytes.Equal(onDisk, tc.data) {
			t.Errorf("%s logo: stored bytes differ from the upload", tc.name)
		}
		if previous != "" {
			if _, err := os.Stat(previous); !os.IsNotExist(err) {
				t.Errorf("%s logo: the replaced image %q still exists", tc.name, previous)
			}
		}
		previous = stored

		// The provider row carries the reference.
		row, err := e.st.GetProvider(ctx, id)
		if err != nil {
			t.Fatalf("%s logo: stored provider: %v", tc.name, err)
		}
		cfg, err := ParseProviderConfigStatic(ProviderTypeCustomOpenAI, row.Config)
		if err != nil {
			t.Fatalf("%s logo: stored config does not parse: %v", tc.name, err)
		}
		if cfg.LogoImage != resp.LogoImage {
			t.Errorf("%s logo: config logo_image = %q, want %q", tc.name, cfg.LogoImage, resp.LogoImage)
		}

		// The image is served back authenticated, typed and uncached.
		g := e.authedCall(t, http.MethodGet, logoPath, "", s)
		assertStatus(t, g, http.StatusOK, "serve "+tc.name)
		if got := g.Header().Get("Content-Type"); got != tc.contentType {
			t.Errorf("%s logo: Content-Type = %q, want %q", tc.name, got, tc.contentType)
		}
		if got := g.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("%s logo: Cache-Control = %q, want no-store", tc.name, got)
		}
		if !bytes.Equal(g.Body.Bytes(), tc.data) {
			t.Errorf("%s logo: served bytes differ from the upload", tc.name)
		}

		// The page's settings response names the image so the console can
		// render it.
		d := e.authedCall(t, http.MethodGet, "/api/admin/custom-providers/"+id, "", s)
		assertStatus(t, d, http.StatusOK, "detail after "+tc.name)
		var detail struct {
			Settings struct {
				LogoImage string `json:"logo_image"`
			} `json:"settings"`
		}
		decodeJSON(t, d, &detail)
		if detail.Settings.LogoImage != resp.LogoImage {
			t.Errorf("%s logo: settings logo_image = %q, want %q", tc.name, detail.Settings.LogoImage, resp.LogoImage)
		}
	}

	// The console's settings save rebuilds the config without the image
	// field: the stored reference survives it.
	w = e.authedCall(t, http.MethodPut, "/api/admin/custom-providers/"+id,
		`{"name":"Logo Provider","endpoint":"https://api.openai.com/v1","tag":"logo-provider",`+
			`"capabilities":{"streaming":true,"tools":true}}`, s)
	assertStatus(t, w, http.StatusOK, "settings save")
	row, err := e.st.GetProvider(ctx, id)
	if err != nil {
		t.Fatalf("provider after settings save: %v", err)
	}
	cfg, err := ParseProviderConfigStatic(ProviderTypeCustomOpenAI, row.Config)
	if err != nil {
		t.Fatalf("config after settings save: %v", err)
	}
	if cfg.LogoImage == "" {
		t.Error("a settings save dropped the logo reference")
	}

	refused := []struct {
		name string
		data []byte
	}{
		{"svg", []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="1" height="1"></svg>`)},
		{"gif", []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;")},
		{"oversize", append(encodeTestPNG(t), make([]byte, maxLogoBytes)...)},
	}
	for _, tc := range refused {
		body := fmt.Sprintf(`{"data":%q}`, base64.StdEncoding.EncodeToString(tc.data))
		w := e.authedCall(t, http.MethodPost, logoPath, body, s)
		assertStatus(t, w, http.StatusBadRequest, "refuse "+tc.name)
	}
	// A refusal stores nothing.
	if files := logoFiles(t, logosDir); len(files) != 1 {
		t.Errorf("logos dir holds %d file(s) after the refusals (%v), want the one accepted image", len(files), files)
	}

	// Removing the image clears the reference and the file: the console is
	// back to its default mark.
	w = e.authedCall(t, http.MethodDelete, logoPath, "", s)
	assertStatus(t, w, http.StatusOK, "remove logo")
	if _, err := os.Stat(previous); !os.IsNotExist(err) {
		t.Errorf("removed logo %q still exists", previous)
	}
	d := e.authedCall(t, http.MethodGet, "/api/admin/custom-providers/"+id, "", s)
	assertStatus(t, d, http.StatusOK, "detail after removal")
	var detail struct {
		Settings struct {
			LogoImage string `json:"logo_image"`
		} `json:"settings"`
	}
	decodeJSON(t, d, &detail)
	if detail.Settings.LogoImage != "" {
		t.Errorf("settings logo_image after removal = %q, want empty", detail.Settings.LogoImage)
	}
	w = e.authedCall(t, http.MethodGet, logoPath, "", s)
	assertStatus(t, w, http.StatusNotFound, "logo after removal")

	// Deleting the provider takes its stored image with it.
	body := fmt.Sprintf(`{"data":%q}`, base64.StdEncoding.EncodeToString(encodeTestPNG(t)))
	w = e.authedCall(t, http.MethodPost, logoPath, body, s)
	assertStatus(t, w, http.StatusOK, "upload before provider delete")
	w = e.authedCall(t, http.MethodDelete, "/api/admin/providers/"+id, "", s)
	assertStatus(t, w, http.StatusOK, "delete provider")
	if files := logoFiles(t, logosDir); len(files) != 0 {
		t.Errorf("logos dir holds %d file(s) after the provider delete (%v), want none", len(files), files)
	}
}
