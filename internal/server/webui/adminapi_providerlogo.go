package webui

// Provider logos: a custom provider's card mark may be an uploaded raster
// image — PNG, JPEG or WebP, at most 200 KiB, decided from the bytes and
// never from the file name. SVG is refused: it is markup and would execute
// in the console's origin. The image lives in the server's data directory
// under logos/, the provider row carries only the server-chosen file name,
// and the console reads the bytes back through the authenticated route
// below. The upload is JSON with base64 — the CSRF layer admits
// application/json on mutations, so a multipart body would be a 415.

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"

	"github.com/tubeof/proxyllm/internal/storage"
)

const (
	// maxProviderLogoBytes caps the decoded image; the request body cap
	// leaves room for its base64 form and the JSON envelope.
	maxProviderLogoBytes = 200 << 10
	maxProviderLogoBody  = 300 << 10
	providerLogoDirName  = "logos"
)

// providerLogoTypes maps the sniffed content type to the stored extension.
var providerLogoTypes = map[string]string{
	"image/png":  ".png",
	"image/jpeg": ".jpg",
	"image/webp": ".webp",
}

// providerLogoContentTypes maps a stored extension back to the response
// content type.
var providerLogoContentTypes = map[string]string{
	".png":  "image/png",
	".jpg":  "image/jpeg",
	".webp": "image/webp",
}

// withLogoImage returns raw with its "logo_image" field set to name, or the
// field removed when name is empty. Used to preserve the reference across a
// settings save that does not carry it, and to clear it on removal.
func withLogoImage(raw json.RawMessage, name string) (json.RawMessage, error) {
	blob := map[string]json.RawMessage{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &blob); err != nil {
			return nil, err
		}
		if blob == nil {
			blob = map[string]json.RawMessage{}
		}
	}
	if name == "" {
		delete(blob, "logo_image")
	} else {
		enc, err := json.Marshal(name)
		if err != nil {
			return nil, err
		}
		blob["logo_image"] = enc
	}
	return json.Marshal(blob)
}

// lastCustomProviderLogoName is the stored image file of the provider group
// the row belongs to, returned only when the row is its last member (deleting
// any other key leaves the group's image alone). "" when there is none.
func (a *AdminAPI) lastCustomProviderLogoName(ctx context.Context, id string) string {
	row, err := a.store.GetProvider(ctx, id)
	if err != nil || row.Type != ProviderTypeCustomOpenAI {
		return ""
	}
	group, err := a.customProviderGroup(ctx, *row)
	if err != nil || len(group) != 1 {
		return ""
	}
	return providerConfigOf(*row).LogoImage
}

// removeProviderLogo deletes one stored image; a missing file is fine.
func (a *AdminAPI) removeProviderLogo(name string) {
	if name == "" || a.logoDir == "" {
		return
	}
	_ = os.Remove(filepath.Join(a.logoDir, providerLogoDirName, name))
}

// postCustomProviderLogo stores an uploaded image for the provider group and
// points every row of the group at it. A previous image is replaced, never
// accumulated.
func (a *AdminAPI) postCustomProviderLogo(w http.ResponseWriter, r *http.Request) {
	row, err := a.customProviderRow(r.Context(), r.PathValue("id"))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	group, err := a.customProviderGroup(r.Context(), row)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if a.logoDir == "" {
		writeError(w, http.StatusInternalServerError, "logo storage is not configured")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxProviderLogoBody)
	var req struct {
		Data string `json:"data"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request")
		return
	}
	data, err := base64.StdEncoding.DecodeString(req.Data)
	if err != nil {
		writeError(w, http.StatusBadRequest, "image must be base64")
		return
	}
	if len(data) == 0 {
		writeError(w, http.StatusBadRequest, "image is empty")
		return
	}
	if len(data) > maxProviderLogoBytes {
		writeError(w, http.StatusBadRequest, "image must be at most 200 KiB")
		return
	}
	ext, ok := providerLogoTypes[http.DetectContentType(data)]
	if !ok {
		writeError(w, http.StatusBadRequest, "image must be a PNG, JPEG or WebP")
		return
	}

	// The name is minted here, never chosen by the client: a random suffix
	// makes each upload a new URL, so a replaced image is never served from a
	// cache.
	nonce := make([]byte, 4)
	if _, err := rand.Read(nonce); err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	head := group[0]
	name := head.ID + "-" + hex.EncodeToString(nonce) + ext
	dir := filepath.Join(a.logoDir, providerLogoDirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	previous := providerConfigOf(head).LogoImage
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	for _, member := range group {
		raw, err := withLogoImage(member.Config, name)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "internal error")
			return
		}
		if err := a.store.PutProvider(r.Context(), storage.Provider{
			ID: member.ID, Type: member.Type, Name: member.Name, Config: raw,
		}); err != nil {
			writeStoreError(w, err)
			return
		}
	}
	if previous != "" && previous != name {
		_ = os.Remove(filepath.Join(dir, previous))
	}
	if a.reloadProviders != nil {
		a.reloadProviders()
	}
	writeJSON(w, http.StatusOK, map[string]any{"logo_image": name})
}

// getCustomProviderLogo serves the stored image to the console. The route is
// session-gated like the rest of the admin surface; no-store keeps a replaced
// image from being served out of a cache.
func (a *AdminAPI) getCustomProviderLogo(w http.ResponseWriter, r *http.Request) {
	row, err := a.customProviderRow(r.Context(), r.PathValue("id"))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	group, err := a.customProviderGroup(r.Context(), row)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	name := providerConfigOf(group[0]).LogoImage
	contentType, ok := providerLogoContentTypes[filepath.Ext(name)]
	if name == "" || !ok || filepath.Base(name) != name {
		writeError(w, http.StatusNotFound, "no logo")
		return
	}
	// #nosec G304 -- name is a validated bare file name inside the
	// server-owned logos directory (checkLogoImage), never a client path.
	data, err := os.ReadFile(filepath.Join(a.logoDir, providerLogoDirName, name))
	if err != nil {
		writeError(w, http.StatusNotFound, "no logo")
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(data)
}

// deleteCustomProviderLogo clears the reference on every row of the group and
// removes the stored file, so the console falls back to its default mark.
func (a *AdminAPI) deleteCustomProviderLogo(w http.ResponseWriter, r *http.Request) {
	row, err := a.customProviderRow(r.Context(), r.PathValue("id"))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	group, err := a.customProviderGroup(r.Context(), row)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	previous := providerConfigOf(group[0]).LogoImage
	if previous != "" {
		for _, member := range group {
			raw, err := withLogoImage(member.Config, "")
			if err != nil {
				writeError(w, http.StatusInternalServerError, "internal error")
				return
			}
			if err := a.store.PutProvider(r.Context(), storage.Provider{
				ID: member.ID, Type: member.Type, Name: member.Name, Config: raw,
			}); err != nil {
				writeStoreError(w, err)
				return
			}
		}
		if a.logoDir != "" {
			_ = os.Remove(filepath.Join(a.logoDir, providerLogoDirName, previous))
		}
	}
	if a.reloadProviders != nil {
		a.reloadProviders()
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
