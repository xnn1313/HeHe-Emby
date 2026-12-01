package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestM5XEndpoints(t *testing.T) {
	h, code := testHandler(t)
	token := setupAndLogin(t, h, code)

	// prefs round-trip
	rec := doReq(t, h, "POST", "/api/me/prefs", token, `{"poster_scale":1.3,"merge_libraries":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("set prefs: %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, h, "GET", "/api/me/prefs", token, "")
	var prefs struct {
		Prefs map[string]any `json:"prefs"`
	}
	json.Unmarshal(rec.Body.Bytes(), &prefs)
	if prefs.Prefs["poster_scale"] != 1.3 {
		t.Fatalf("prefs = %v", prefs.Prefs)
	}

	// change own password
	rec = doReq(t, h, "POST", "/api/me/password", token, `{"current_password":"wrong","new_password":"secret2"}`)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad current password: %d", rec.Code)
	}
	rec = doReq(t, h, "POST", "/api/me/password", token, `{"current_password":"secret1","new_password":"secret2"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("change password: %d %s", rec.Code, rec.Body.String())
	}

	// library with a poster for cover + dynamic library
	dir := t.TempDir()
	md := filepath.Join(dir, "media", "Film (2020)")
	os.MkdirAll(md, 0o755)
	os.WriteFile(filepath.Join(md, "Film.2020.mkv"), []byte("x"), 0o644)
	img := image.NewRGBA(image.Rect(0, 0, 80, 120))
	for y := 0; y < 120; y++ {
		for x := 0; x < 80; x++ {
			img.Set(x, y, color.RGBA{200, 100, 50, 255})
		}
	}
	var buf bytes.Buffer
	jpeg.Encode(&buf, img, nil)
	os.WriteFile(filepath.Join(md, "poster.jpg"), buf.Bytes(), 0o644)

	rec = doReq(t, h, "POST", "/api/libraries", token, fmt.Sprintf(`{"name":"Films","type":"movie","mode":"normal","paths":[%q]}`, filepath.Join(dir, "media")))
	if rec.Code != http.StatusOK {
		t.Fatalf("create library: %d %s", rec.Code, rec.Body.String())
	}
	var libResp struct {
		Library struct {
			ID int64 `json:"id"`
		} `json:"library"`
	}
	json.Unmarshal(rec.Body.Bytes(), &libResp)
	libID := libResp.Library.ID
	rec = doReq(t, h, "POST", fmt.Sprintf("/api/libraries/%d/scan", libID), token, "")
	if rec.Code != http.StatusOK && rec.Code != http.StatusAccepted {
		t.Fatalf("scan: %d %s", rec.Code, rec.Body.String())
	}
	waitScan(t, h, token, libID)

	// cover generate + serve
	rec = doReq(t, h, "POST", fmt.Sprintf("/api/libraries/%d/cover", libID), token, `{"style":{"layout":"grid2","show_text":false,"animated":true}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("cover generate: %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, h, "GET", fmt.Sprintf("/api/libraries/%d/cover", libID), token, "")
	if rec.Code != http.StatusOK || rec.Body.Len() < 500 {
		t.Fatalf("cover serve: %d len=%d", rec.Code, rec.Body.Len())
	}
	rec = doReq(t, h, "GET", fmt.Sprintf("/api/libraries/%d/cover?animated=1", libID), token, "")
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte("acTL")) {
		t.Fatalf("apng serve: %d", rec.Code)
	}

	// dynamic preview + create + items
	rec = doReq(t, h, "POST", "/api/libraries/dynamic/preview", token, `{"rules":{"type":"movie"}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("dynamic preview: %d %s", rec.Code, rec.Body.String())
	}
	var prev struct {
		Total int `json:"total"`
	}
	json.Unmarshal(rec.Body.Bytes(), &prev)
	if prev.Total != 1 {
		t.Fatalf("preview total = %d", prev.Total)
	}
	rec = doReq(t, h, "POST", "/api/libraries", token, `{"name":"All Movies","type":"dynamic","dynamic_rules":{"type":"movie"}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("create dynamic: %d %s", rec.Code, rec.Body.String())
	}
	json.Unmarshal(rec.Body.Bytes(), &libResp)
	rec = doReq(t, h, "GET", fmt.Sprintf("/api/libraries/%d/items", libResp.Library.ID), token, "")
	var items struct {
		Total int `json:"total"`
	}
	json.Unmarshal(rec.Body.Bytes(), &items)
	if items.Total != 1 {
		t.Fatalf("dynamic items total = %d (%s)", items.Total, rec.Body.String())
	}

	// SyncMediaInfo
	rec = doReq(t, h, "GET", fmt.Sprintf("/api/libraries/%d/items", libID), token, "")
	var list struct {
		Items []struct {
			ID int64 `json:"id"`
		} `json:"items"`
	}
	json.Unmarshal(rec.Body.Bytes(), &list)
	if len(list.Items) != 1 {
		t.Fatalf("items = %v", list)
	}
	rec = doReq(t, h, "POST", fmt.Sprintf("/emby/Items/%d/SyncMediaInfo", list.Items[0].ID), token, `{"format":{"duration":"5400.0","bit_rate":"8000000"},"streams":[]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("sync mediainfo: %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, h, "GET", fmt.Sprintf("/api/items/%d", list.Items[0].ID), token, "")
	var detail struct {
		Item struct {
			Files []struct {
				Bitrate int64 `json:"bitrate"`
			} `json:"files"`
		} `json:"item"`
	}
	json.Unmarshal(rec.Body.Bytes(), &detail)
	if len(detail.Item.Files) == 0 || detail.Item.Files[0].Bitrate != 8000000 {
		t.Fatalf("bitrate not stored: %s", rec.Body.String())
	}

	// ratings + plugins settings
	rec = doReq(t, h, "POST", "/api/admin/settings/ratings", token, `{"douban_enabled":true,"mdblist_api_key":"abc12345"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("ratings settings: %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, h, "GET", "/api/admin/plugins", token, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("plugins list: %d %s", rec.Code, rec.Body.String())
	}
}

func setupAndLogin(t *testing.T, h http.Handler, code string) string {
	t.Helper()
	rec := doReq(t, h, "POST", "/api/setup", "", fmt.Sprintf(`{"code":%q,"username":"admin","password":"secret1","database":"sqlite"}`, code))
	if rec.Code != http.StatusOK {
		t.Fatalf("setup: %d %s", rec.Code, rec.Body.String())
	}
	var j struct {
		Token string `json:"token"`
	}
	json.Unmarshal(rec.Body.Bytes(), &j)
	return j.Token
}

func doReq(t *testing.T, h http.Handler, method, path, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func waitScan(t *testing.T, h http.Handler, token string, libID int64) {
	t.Helper()
	for i := 0; i < 100; i++ {
		rec := doReq(t, h, "GET", fmt.Sprintf("/api/libraries/%d/scan-status", libID), token, "")
		var j struct {
			Scan struct {
				Status string `json:"status"`
			} `json:"scan"`
		}
		json.Unmarshal(rec.Body.Bytes(), &j)
		if j.Scan.Status == "done" || j.Scan.Status == "completed" {
			return
		}
		if j.Scan.Status == "failed" {
			t.Fatalf("scan failed: %s", rec.Body.String())
		}
	}
	t.Fatal("scan did not finish")
}
