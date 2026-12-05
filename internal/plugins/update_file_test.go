package plugins

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"
)

func buildTestEtherPkg(t *testing.T, id, version string, network []string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	man := map[string]any{
		"id":          id,
		"name":        "File Update Test",
		"version":     version,
		"description": "Test plugin for in-place file update.",
		"ether": map[string]any{
			"protocol": 1,
			"kind":     "extension",
			"summary":  "Test plugin for in-place file update.",
			"runtime":  map[string]any{"kind": "hosted", "entry": "plugin.js"},
			"permissions": map[string]any{
				"network": network,
			},
			"settings": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"note": map[string]any{"type": "string", "title": "Note"},
				},
			},
		},
	}
	manBytes, err := json.Marshal(man)
	if err != nil {
		t.Fatal(err)
	}
	fw, err := zw.Create("manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write(manBytes); err != nil {
		t.Fatal(err)
	}
	cw, err := zw.Create("plugin.js")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cw.Write([]byte(`export function handle() { return { status: 200, body: { ok: true } }; }`)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestUpdateFromPackageInPlace(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t)
	m := env.m
	h := m.Handler()

	const id = "org.example.file-update"
	pkgV1 := buildTestEtherPkg(t, id, "1.0.0", []string{"example.com"})
	prev, err := m.PreviewInstall(ctx, Source{Kind: "pkg", Pkg: pkgV1})
	if err != nil {
		t.Fatalf("preview v1: %v", err)
	}
	if _, err := m.Install(ctx, prev, InstallOptions{
		Grants:   Grants{Viewers: []int64{42}},
		Settings: map[string]any{"note": "keep-me"},
	}); err != nil {
		t.Fatalf("install v1: %v", err)
	}

	// 1. Mismatched plugin ID is rejected with 400.
	wrongID := buildTestEtherPkg(t, "org.example.other", "1.1.0", []string{"example.com"})
	req := httptest.NewRequest(http.MethodPost, "/"+id+"/update", bytes.NewReader(wrongID))
	req.Header.Set("Content-Type", "application/octet-stream")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("mismatched ID status=%d want 400 body=%s", rec.Code, rec.Body.String())
	}

	// 2. Older SemVer downgrade is rejected.
	older := buildTestEtherPkg(t, id, "0.9.0", []string{"example.com"})
	req = httptest.NewRequest(http.MethodPost, "/"+id+"/update", bytes.NewReader(older))
	req.Header.Set("Content-Type", "application/octet-stream")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code == http.StatusOK {
		t.Fatalf("downgrade unexpectedly succeeded: %s", rec.Body.String())
	}

	// 3. In-place multipart update to 1.1.0 preserves settings, grants, and sets PrevVersion.
	pkgV2 := buildTestEtherPkg(t, id, "1.1.0", []string{"example.com"})
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, err := mw.CreateFormFile("package", "file-update.etherpkg")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(pkgV2); err != nil {
		t.Fatal(err)
	}
	if err := mw.WriteField("options", `{}`); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest(http.MethodPost, "/"+id+"/update", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("update v2 status=%d body=%s", rec.Code, rec.Body.String())
	}
	var sum Summary
	if err := json.Unmarshal(rec.Body.Bytes(), &sum); err != nil {
		t.Fatal(err)
	}
	if sum.Version != "1.1.0" || sum.PrevVersion != "1.0.0" {
		t.Fatalf("summary version=%q prev=%q, want 1.1.0 / 1.0.0", sum.Version, sum.PrevVersion)
	}
	gotSettings, err := m.store.settings(ctx, id)
	if err != nil || gotSettings.Settings["note"] != "keep-me" {
		t.Fatalf("settings lost on update: %v err=%v", gotSettings, err)
	}
	gotGrants, err := m.store.grants(ctx, id)
	if err != nil || len(gotGrants.Viewers) != 1 || gotGrants.Viewers[0] != 42 {
		t.Fatalf("grants lost on update: %+v err=%v", gotGrants, err)
	}

	// 4. Permission increase requires explicit acceptAddedPermissions.
	pkgV3 := buildTestEtherPkg(t, id, "1.2.0", []string{"example.com", "api.example.org"})
	req = httptest.NewRequest(http.MethodPost, "/"+id+"/update", bytes.NewReader(pkgV3))
	req.Header.Set("Content-Type", "application/octet-stream")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code == http.StatusOK {
		t.Fatalf("permission increase unexpectedly succeeded without approval")
	}
	var body3 bytes.Buffer
	mw3 := multipart.NewWriter(&body3)
	part3, _ := mw3.CreateFormFile("package", "file-update-1.2.0.etherpkg")
	_, _ = part3.Write(pkgV3)
	_ = mw3.WriteField("options", `{"acceptAddedPermissions":true}`)
	_ = mw3.Close()
	req = httptest.NewRequest(http.MethodPost, "/"+id+"/update", &body3)
	req.Header.Set("Content-Type", mw3.FormDataContentType())
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("approved v3 update status=%d body=%s", rec.Code, rec.Body.String())
	}
}
