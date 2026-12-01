package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/s4ros/s4cred/internal/blob"
	"github.com/s4ros/s4cred/internal/store"
)

const origin = "https://notes.example"

func setup(t *testing.T, count, size int64) http.Handler {
	t.Helper()
	handler, _ := setupIn(t, count, size)
	return handler
}

func setupIn(t *testing.T, count, size int64) (http.Handler, string) {
	t.Helper()
	dir := t.TempDir()
	s, err := store.Open(filepath.Join(dir, "notes.db"), count, size)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	blobs, err := blob.Open(filepath.Join(dir, "files"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = blobs.Close() })
	return New(s, blobs, origin, fstest.MapFS{
		"index.html": &fstest.MapFile{Data: []byte("index")},
		"app.js":     &fstest.MapFile{Data: []byte("script")},
		"style.css":  &fstest.MapFile{Data: []byte("style")},
	}, AdminConfig{}), dir
}

func enc(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func request(h http.Handler, method, path, body, originValue, contentType string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if originValue != "" {
		req.Header.Set("Origin", originValue)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func post(h http.Handler, path, body string) *httptest.ResponseRecorder {
	return request(h, "POST", path, body, origin, "application/json")
}

var codeSeq atomic.Int64

func nextCode() string {
	n := codeSeq.Add(1)
	alphabet := []byte("0123456789abcdefghjkmnpqrstvwxyz")
	out := bytes.Repeat([]byte{'0'}, 16)
	for i := 15; i >= 0 && n > 0; i-- {
		out[i] = alphabet[n%32]
		n /= 32
	}
	return string(out)
}

func testSecret(flags byte) []byte {
	n := 110
	if flags == 1 {
		n = 154
	}
	secret := bytes.Repeat([]byte{0x11}, n)
	secret[0] = 0x02
	secret[1] = flags
	return secret
}

func createBodyFor(t *testing.T, code string, ciphertext, nonce, token []byte, ttl int64) string {
	t.Helper()
	hash := sha256.Sum256(token)
	idHash := sha256.Sum256([]byte(code))
	b, err := json.Marshal(map[string]any{
		"ciphertext": enc(ciphertext), "nonce": enc(nonce), "ttl": ttl, "read_token_hash": enc(hash[:]),
		"id_hash": enc(idHash[:]), "link_secret": enc(testSecret(0)),
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func createBody(t *testing.T, ciphertext, nonce, token []byte, ttl int64) string {
	t.Helper()
	return createBodyFor(t, nextCode(), ciphertext, nonce, token, ttl)
}

func createNote(t *testing.T, h http.Handler, ciphertext, nonce, token []byte, ttl int64) string {
	t.Helper()
	code := nextCode()
	w := post(h, "/api/notes", createBodyFor(t, code, ciphertext, nonce, token, ttl))
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	var response map[string]bool
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || len(response) != 1 || !response["ok"] {
		t.Fatalf("create response: %s, %v", w.Body.String(), err)
	}
	return code
}

func TestCreateConsumeAndMissingTokens(t *testing.T) {
	h := setup(t, 10, 10000)
	ciphertext, nonce, token := bytes.Repeat([]byte{0xa1}, 17), bytes.Repeat([]byte{0xb2}, 12), bytes.Repeat([]byte{0xc3}, 32)
	id := createNote(t, h, ciphertext, nonce, token, 3600)
	path := "/api/notes/" + id + "/consume"
	for _, body := range []string{
		`{}`, `null`, `[]`, `123`, `"string"`, `{"read_token":null}`, `{"read_token":123}`,
		`{"read_token":[]}`, `{"read_token":"bad"}`, `{"read_token":"` + enc(token) + `="}`,
		`{"read_token":"` + enc(make([]byte, 32))[:42] + `B"}`,
		`{"read_token":123,"read_token":"` + enc(token) + `"}`,
		`{"read_token":"` + enc(token) + `","read_token":123}`,
		`{"READ_TOKEN":"` + enc(token) + `"}`,
		`{"read_token":"` + enc(bytes.Repeat([]byte{9}, 32)) + `"}`,
		`{"read_token":"` + enc(token) + `","extra":true}`,
		`{"extra":null,"read_token":"` + enc(token) + `"}`,
		`{"read_token":"` + enc(token) + `","READ_TOKEN":"` + enc(token) + `"}`,
	} {
		w := post(h, path, body)
		if w.Code != 404 || w.Body.String() != "{\"error\":\"not_found\"}\n" {
			t.Fatalf("body %s: %d %s", body, w.Code, w.Body.String())
		}
	}
	if w := post(h, path, `{`); w.Code != 400 || !strings.Contains(w.Body.String(), "invalid_note") {
		t.Fatalf("malformed JSON: %d %s", w.Code, w.Body.String())
	}
	w := post(h, path, `{"read_token":"`+enc(token)+`"}`)
	var response map[string]string
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &response) != nil || len(response) != 2 || response["ciphertext"] != enc(ciphertext) || response["nonce"] != enc(nonce) {
		t.Fatalf("consume: %d %s", w.Code, w.Body.String())
	}
	if w = post(h, path, `{"read_token":"`+enc(token)+`"}`); w.Code != 404 || w.Body.String() != "{\"error\":\"not_found\"}\n" {
		t.Fatalf("second consume: %d %s", w.Code, w.Body.String())
	}
}

func TestEntireBodyLimitAndTrailingValues(t *testing.T) {
	h := setup(t, 10, 1000)
	seenChunked := make(chan bool, 20)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenChunked <- len(r.TransferEncoding) == 1 && r.TransferEncoding[0] == "chunked"
		h.ServeHTTP(w, r)
	}))
	defer server.Close()
	send := func(path, body string, chunked bool) (int, string) {
		t.Helper()
		var reader io.Reader = strings.NewReader(body)
		if chunked {
			reader = io.NopCloser(reader)
		}
		req, err := http.NewRequest("POST", server.URL+path, reader)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Origin", origin)
		req.Header.Set("Content-Type", "application/json")
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		response, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if got := <-seenChunked; got != chunked {
			t.Fatalf("chunked transfer = %v, want %v", got, chunked)
		}
		return resp.StatusCode, string(response)
	}
	token := make([]byte, 32)
	code := nextCode()
	create := createBodyFor(t, code, make([]byte, 17), make([]byte, 12), token, 3600)
	for _, chunked := range []bool{false, true} {
		for _, body := range []string{
			create + strings.Repeat(" ", maxBody+1-len(create)),
			create + strings.Repeat(" ", maxBody-len(create)) + "{}",
		} {
			if code, response := send("/api/notes", body, chunked); code != 413 || response != "{\"error\":\"too_large\"}\n" {
				t.Fatalf("oversize create (chunked=%v): %d %s", chunked, code, response)
			}
		}
		for _, body := range []string{create + "{}", create + " null", strings.Replace(create, `"ttl":3600`, `"ttl":3600,"ttl":3600`, 1)} {
			if code, response := send("/api/notes", body, chunked); code != 400 || response != "{\"error\":\"invalid_note\"}\n" {
				t.Fatalf("invalid create (chunked=%v): %d %s", chunked, code, response)
			}
		}
	}
	status, response := send("/api/notes", create+strings.Repeat(" ", maxBody-len(create)), true)
	var created map[string]bool
	if status != 201 || json.Unmarshal([]byte(response), &created) != nil || !created["ok"] {
		t.Fatalf("exact limit create: %d %s", status, response)
	}
	path := "/api/notes/" + code + "/consume"
	consume := `{"read_token":"` + enc(token) + `"}`
	for _, chunked := range []bool{false, true} {
		for _, body := range []string{
			consume + strings.Repeat(" ", maxBody+1-len(consume)),
			consume + strings.Repeat(" ", maxBody-len(consume)) + "{}",
		} {
			if code, response := send(path, body, chunked); code != 413 || response != "{\"error\":\"too_large\"}\n" {
				t.Fatalf("oversize consume (chunked=%v): %d %s", chunked, code, response)
			}
		}
		for _, body := range []string{consume + "{}", consume + " null"} {
			if code, response := send(path, body, chunked); code != 400 || response != "{\"error\":\"invalid_note\"}\n" {
				t.Fatalf("trailing value (chunked=%v): %d %s", chunked, code, response)
			}
		}
	}
	status, response = send(path, consume+strings.Repeat(" ", maxBody-len(consume)), true)
	if status != 200 {
		t.Fatalf("exact limit consume after rejected attempts: %d %s", status, response)
	}
}

func TestCreateValidation(t *testing.T) {
	h := setup(t, 100, 10_000_000)
	token := make([]byte, 32)
	valid := createBody(t, make([]byte, 17), make([]byte, 12), token, 3600)
	var data map[string]any
	if err := json.Unmarshal([]byte(valid), &data); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, field string
		value       any
	}{
		{"short ciphertext", "ciphertext", enc(make([]byte, 16))},
		{"long ciphertext", "ciphertext", enc(make([]byte, store.MaxCiphertext+1))},
		{"padded", "ciphertext", enc(make([]byte, 17)) + "="},
		{"newline", "ciphertext", enc(make([]byte, 17)) + "\n"},
		{"noncanonical bits", "read_token_hash", enc(make([]byte, 32))[:42] + "B"},
		{"short nonce", "nonce", enc(make([]byte, 11))},
		{"short hash", "read_token_hash", enc(make([]byte, 31))},
		{"bad ttl", "ttl", 3601},
		{"fractional ttl", "ttl", 3600.5},
		{"null ttl", "ttl", nil},
		{"unknown field", "password", "not accepted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			copy := make(map[string]any)
			for k, v := range data {
				copy[k] = v
			}
			copy[tc.field] = tc.value
			body, _ := json.Marshal(copy)
			w := post(h, "/api/notes", string(body))
			if w.Code != 400 || w.Body.String() != "{\"error\":\"invalid_note\"}\n" {
				t.Fatalf("%d %s", w.Code, w.Body.String())
			}
		})
	}
	for _, body := range []string{"", "{", valid + "{}", "[]", "null", strings.Replace(valid, `"ttl":3600`, `"ttl":1,"ttl":3600`, 1), strings.Replace(valid, `"nonce":`, `"Nonce":`, 1)} {
		if w := post(h, "/api/notes", body); w.Code != 400 {
			t.Fatalf("invalid JSON/body: %d", w.Code)
		}
	}
	for _, ttl := range []int64{3600, 86400, 604800} {
		createNote(t, h, make([]byte, 17), make([]byte, 12), token, ttl)
	}
}

func TestMaximumAndRequestLimit(t *testing.T) {
	h := setup(t, 5, 3_000_000)
	ciphertext := bytes.Repeat([]byte{0x42}, store.MaxCiphertext)
	nonce, token := make([]byte, 12), make([]byte, 32)
	id := createNote(t, h, ciphertext, nonce, token, 86400)
	w := post(h, "/api/notes/"+id+"/consume", `{"read_token":"`+enc(token)+`"}`)
	var result map[string]string
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result["ciphertext"] != enc(ciphertext) {
		t.Fatalf("maximum-size consume: %d", w.Code)
	}
	w = post(h, "/api/notes", strings.Repeat(" ", maxBody+1))
	if w.Code != 413 || w.Body.String() != "{\"error\":\"too_large\"}\n" {
		t.Fatalf("request limit: %d %s", w.Code, w.Body.String())
	}
}

func TestOriginContentTypeAndCapacity(t *testing.T) {
	h := setup(t, 1, 100)
	body := createBody(t, make([]byte, 17), make([]byte, 12), make([]byte, 32), 3600)
	for _, badOrigin := range []string{"", "null", "https://evil.example", "https://notes.example/", "https://notes.example.evil.example", origin + ", " + origin} {
		w := request(h, "POST", "/api/notes", body, badOrigin, "application/json")
		if w.Code != 403 || w.Body.String() != "{\"error\":\"origin_forbidden\"}\n" {
			t.Fatalf("origin %q: %d %s", badOrigin, w.Code, w.Body.String())
		}
		if w.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Fatal("unexpected CORS response")
		}
	}
	for _, ct := range []string{"", "text/plain", "application/jsonp", "application/json; bad"} {
		w := request(h, "POST", "/api/notes", body, origin, ct)
		if w.Code != 400 {
			t.Fatalf("content type %q: %d", ct, w.Code)
		}
	}
	if w := request(h, "POST", "/api/notes", body, origin, "application/json; charset=utf-8"); w.Code != 201 {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	if w := post(h, "/api/notes", body); w.Code != 503 || w.Body.String() != "{\"error\":\"capacity_exceeded\"}\n" {
		t.Fatalf("capacity: %d %s", w.Code, w.Body.String())
	}
}

func TestStaticHeadersAndGetDoesNotConsume(t *testing.T) {
	h := setup(t, 10, 1000)
	token := make([]byte, 32)
	id := createNote(t, h, make([]byte, 17), make([]byte, 12), token, 3600)
	for _, tc := range []struct{ path, body, contentType string }{
		{"/", "index", "text/html"}, {"/n/" + id, "index", "text/html"},
		{"/app.js", "script", "text/javascript"}, {"/style.css", "style", "text/css"},
	} {
		w := request(h, "GET", tc.path, "", "", "")
		if w.Code != 200 || w.Body.String() != tc.body || !strings.HasPrefix(w.Header().Get("Content-Type"), tc.contentType) {
			t.Fatalf("GET %s: %d %q", tc.path, w.Code, w.Body.String())
		}
		for key, value := range map[string]string{"Cache-Control": "no-store", "Referrer-Policy": "no-referrer", "X-Content-Type-Options": "nosniff", "X-Frame-Options": "DENY"} {
			if w.Header().Get(key) != value {
				t.Fatalf("%s = %q", key, w.Header().Get(key))
			}
		}
		csp := w.Header().Get("Content-Security-Policy")
		for _, part := range []string{"script-src 'self'", "style-src 'self'", "connect-src 'self'", "frame-ancestors 'none'"} {
			if !strings.Contains(csp, part) {
				t.Fatalf("CSP missing %s", part)
			}
		}
	}
	w := post(h, "/api/notes/"+id+"/consume", fmt.Sprintf(`{"read_token":%q}`, enc(token)))
	if w.Code != 200 {
		t.Fatalf("GET consumed note: %d", w.Code)
	}
}

func TestConcurrentAPIConsume(t *testing.T) {
	h := setup(t, 5, 1000)
	token := bytes.Repeat([]byte{1}, 32)
	id := createNote(t, h, make([]byte, 17), make([]byte, 12), token, 3600)
	path := "/api/notes/" + id + "/consume"
	body := fmt.Sprintf(`{"read_token":%q}`, enc(token))
	var success, missing, bad atomic.Int64
	var wg sync.WaitGroup
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			switch post(h, path, body).Code {
			case 200:
				success.Add(1)
			case 404:
				missing.Add(1)
			default:
				bad.Add(1)
			}
		}()
	}
	wg.Wait()
	if success.Load() != 1 || missing.Load() != 49 || bad.Load() != 0 {
		t.Fatalf("success %d missing %d bad %d", success.Load(), missing.Load(), bad.Load())
	}
}

func TestConcurrentCanceledConsumesDoNotDelete(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notes.db")
	s, err := store.Open(path, 10, 1000)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	blobs, err := blob.Open(filepath.Join(filepath.Dir(path), "files"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = blobs.Close() })
	h := New(s, blobs, origin, fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("index")}}, AdminConfig{})
	token := make([]byte, 32)
	id := createNote(t, h, make([]byte, 17), make([]byte, 12), token, 3600)
	other, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	conn, err := other.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	defer conn.ExecContext(context.Background(), "ROLLBACK")
	consumePath := "/api/notes/" + id + "/consume"
	body := fmt.Sprintf(`{"read_token":%q}`, enc(token))
	const n = 7
	results := make(chan *httptest.ResponseRecorder, n)
	for range n {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
			defer cancel()
			req := httptest.NewRequest("POST", consumePath, strings.NewReader(body)).WithContext(ctx)
			req.Header.Set("Origin", origin)
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			results <- w
		}()
	}
	for range n {
		select {
		case w := <-results:
			if w.Code != 500 || w.Body.String() != "{\"error\":\"internal_error\"}\n" {
				t.Errorf("canceled consume: %d %s", w.Code, w.Body.String())
			}
		case <-time.After(2 * time.Second):
			t.Fatal("consume did not stop while external write lock was held")
		}
	}
	if _, err := conn.ExecContext(context.Background(), "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	if w := post(h, consumePath, body); w.Code != 200 {
		t.Fatalf("canceled attempts consumed note: %d %s", w.Code, w.Body.String())
	}
}

func TestExpiredAndMissingHaveSameResponse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notes.db")
	s, err := store.Open(path, 10, 1000)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	blobs, err := blob.Open(filepath.Join(filepath.Dir(path), "files"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = blobs.Close() })
	h := New(s, blobs, origin, fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("index")}}, AdminConfig{})
	token := make([]byte, 32)
	id := createNote(t, h, make([]byte, 17), make([]byte, 12), token, 3600)
	other, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err := other.Exec(`UPDATE notes SET expires_at = 0`); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"read_token":%q}`, enc(token))
	expired := post(h, "/api/notes/"+id+"/consume", body)
	missing := post(h, "/api/notes/"+enc(bytes.Repeat([]byte{0xff}, 32))+"/consume", body)
	if expired.Code != 404 || missing.Code != 404 || expired.Body.String() != missing.Body.String() {
		t.Fatalf("expired: %d %s; missing: %d %s", expired.Code, expired.Body, missing.Code, missing.Body)
	}
}

func TestForbiddenConsumeDoesNotDelete(t *testing.T) {
	h := setup(t, 5, 1000)
	token := make([]byte, 32)
	id := createNote(t, h, make([]byte, 17), make([]byte, 12), token, 3600)
	path, body := "/api/notes/"+id+"/consume", fmt.Sprintf(`{"read_token":%q}`, enc(token))
	for _, badOrigin := range []string{"", "null", "https://evil.example"} {
		w := request(h, "POST", path, body, badOrigin, "application/json")
		if w.Code != 403 {
			t.Fatalf("origin %q: %d", badOrigin, w.Code)
		}
	}
	req := httptest.NewRequest("POST", path, strings.NewReader(body))
	req.Header.Add("Origin", origin)
	req.Header.Add("Origin", origin)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 403 {
		t.Fatalf("multiple origins: %d", w.Code)
	}
	if w = post(h, path, body); w.Code != 200 {
		t.Fatalf("forbidden requests consumed note: %d", w.Code)
	}
}

func TestShortLinkMaterialAndLegacyConsume(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notes.db")
	db, err := store.Open(path, 10, 10000)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	blobs, err := blob.Open(filepath.Join(filepath.Dir(path), "files"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = blobs.Close() })
	h := New(db, blobs, origin, fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("index")}}, AdminConfig{})
	ciphertext, nonce, token := bytes.Repeat([]byte{0xa1}, 17), bytes.Repeat([]byte{0xb2}, 12), bytes.Repeat([]byte{0xc3}, 32)
	code := "k7hm2pqx9vjw4nrt"
	body := createBodyFor(t, code, ciphertext, nonce, token, 3600)
	var without map[string]any
	if err := json.Unmarshal([]byte(body), &without); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"id_hash", "link_secret"} {
		copy := mapsClone(without)
		delete(copy, field)
		encoded, _ := json.Marshal(copy)
		if w := post(h, "/api/notes", string(encoded)); w.Code != 400 || !strings.Contains(w.Body.String(), "invalid_note") {
			t.Fatalf("missing %s: %d %s", field, w.Code, w.Body.String())
		}
	}
	badSecret := testSecret(0)
	badSecret[0] = 0x01
	bad := mapsClone(without)
	bad["link_secret"] = enc(badSecret)
	encoded, _ := json.Marshal(bad)
	if w := post(h, "/api/notes", string(encoded)); w.Code != 400 {
		t.Fatalf("bad seal: %d %s", w.Code, w.Body.String())
	}
	mismatch := mapsClone(without)
	mismatch["link_secret"] = enc(testSecret(1)[:110])
	encoded, _ = json.Marshal(mismatch)
	if w := post(h, "/api/notes", string(encoded)); w.Code != 400 {
		t.Fatalf("flag mismatch: %d %s", w.Code, w.Body.String())
	}
	if w := post(h, "/api/notes", body); w.Code != 201 || w.Body.String() != "{\"ok\":true}\n" || strings.Contains(w.Body.String(), code) {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	if w := request(h, "GET", "/n/"+code, "", "", ""); w.Code != 200 || w.Body.String() != "index" {
		t.Fatalf("GET note page: %d %s", w.Code, w.Body.String())
	}
	material := "/api/notes/" + strings.ToUpper(code) + "/material"
	if w := request(h, "POST", material, `{}`, "", "application/json"); w.Code != 403 {
		t.Fatalf("material origin: %d", w.Code)
	}
	if w := post(h, material, `{"extra":1}`); w.Code != 404 {
		t.Fatalf("material body: %d %s", w.Code, w.Body.String())
	}
	if w := post(h, material, `{`); w.Code != 400 {
		t.Fatalf("malformed material: %d %s", w.Code, w.Body.String())
	}
	secret := enc(testSecret(0))
	for range 2 {
		w := post(h, material, `{}`)
		var got map[string]string
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || got["link_secret"] != secret {
			t.Fatalf("material: %d %s", w.Code, w.Body.String())
		}
	}
	if w := post(h, "/api/notes/iiiiiiiiiiiiiiii/material", `{}`); w.Code != 404 {
		t.Fatalf("malformed code: %d", w.Code)
	}
	if w := post(h, "/api/notes/"+code+"/consume", `{"read_token":"`+enc(token)+`"}`); w.Code != 200 {
		t.Fatalf("consume: %d %s", w.Code, w.Body.String())
	}
	if w := post(h, material, `{}`); w.Code != 404 || w.Body.String() != "{\"error\":\"not_found\"}\n" {
		t.Fatalf("material after consume: %d %s", w.Code, w.Body.String())
	}
	legacyToken := bytes.Repeat([]byte{0x44}, 32)
	legacyHash := sha256.Sum256(legacyToken)
	legacyID, err := db.Create(context.Background(), ciphertext, nonce, legacyHash[:], 86400)
	if err != nil {
		t.Fatal(err)
	}
	if w := post(h, "/api/notes/"+legacyID+"/material", `{}`); w.Code != 404 {
		t.Fatalf("legacy material: %d", w.Code)
	}
	if w := post(h, "/api/notes/"+legacyID+"/consume", `{"read_token":"`+enc(legacyToken)+`"}`); w.Code != 200 {
		t.Fatalf("legacy consume: %d %s", w.Code, w.Body.String())
	}
	if w := post(h, "/api/notes/"+legacyID+"/consume", `{"read_token":"`+enc(legacyToken)+`"}`); w.Code != 404 {
		t.Fatalf("second legacy consume: %d", w.Code)
	}
}

func TestAdminDisabledIsNotFound(t *testing.T) {
	h := setup(t, 10, 10000)
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/admin"},
		{http.MethodGet, "/admin/login"},
		{http.MethodPost, "/admin/login"},
		{http.MethodPost, "/admin/logout"},
	} {
		w := request(h, tc.method, tc.path, "username=a&password=b", origin, "application/x-www-form-urlencoded")
		if w.Code != http.StatusNotFound || w.Body.String() != "{\"error\":\"not_found\"}\n" {
			t.Fatalf("%s %s: %d %s", tc.method, tc.path, w.Code, w.Body.String())
		}
	}
}

func setupAdmin(t *testing.T, originValue string) *Server {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "notes.db"), 10, 10000)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	blobs, err := blob.Open(filepath.Join(dir, "files"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = blobs.Close() })
	return newServer(db, blobs, originValue, fstest.MapFS{
		"index.html": &fstest.MapFile{Data: []byte("index")},
		"app.js":     &fstest.MapFile{Data: []byte("script")},
		"style.css":  &fstest.MapFile{Data: []byte("style")},
	}, AdminConfig{Username: "operator", Password: "correct-horse-battery"})
}

func adminLogin(h http.Handler, originValue, user, pass string) *httptest.ResponseRecorder {
	body := url.Values{"username": {user}, "password": {pass}}.Encode()
	return request(h, http.MethodPost, "/admin/login", body, originValue, "application/x-www-form-urlencoded")
}

func withSession(h http.Handler, method, path, cookie string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	if cookie != "" {
		req.AddCookie(&http.Cookie{Name: "s4cred_admin", Value: cookie})
	}
	if method == http.MethodPost {
		req.Header.Set("Origin", origin)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func sessionCookie(w *httptest.ResponseRecorder) *http.Cookie {
	for _, cookie := range w.Result().Cookies() {
		if cookie.Name == "s4cred_admin" {
			return cookie
		}
	}
	return nil
}

func TestAdminLoginDashboardAndLockout(t *testing.T) {
	srv := setupAdmin(t, origin)
	current := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)
	srv.now = func() time.Time { return current }
	h := http.Handler(srv)

	if w := request(h, http.MethodGet, "/admin", "", "", ""); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/admin/login" {
		t.Fatalf("anonymous dashboard: %d %s", w.Code, w.Header().Get("Location"))
	}
	loginPage := request(h, http.MethodGet, "/admin/login", "", "", "")
	if loginPage.Code != http.StatusOK || !strings.Contains(loginPage.Body.String(), "Sign in") || sessionCookie(loginPage) != nil || loginPage.Header().Get("Cache-Control") != "no-store" || loginPage.Header().Get("Referrer-Policy") != "same-origin" || !strings.Contains(loginPage.Header().Get("Content-Security-Policy"), "default-src 'none'") {
		t.Fatalf("login page: %d %s", loginPage.Code, loginPage.Body.String())
	}
	polish := request(h, http.MethodGet, "/admin/login?lang=pl", "", "", "")
	if polish.Code != http.StatusOK || !strings.Contains(polish.Body.String(), "Zaloguj") {
		t.Fatalf("polish login: %d %s", polish.Code, polish.Body.String())
	}
	if cookie := polish.Result().Cookies(); len(cookie) != 1 || cookie[0].Name != "s4cred_admin_lang" || cookie[0].Value != "pl" || cookie[0].Path != "/admin" {
		t.Fatalf("language cookie: %+v", cookie)
	}
	if w := request(h, http.MethodPost, "/admin/login", "username=operator&password=correct-horse-battery", "", "application/x-www-form-urlencoded"); w.Code != http.StatusForbidden || sessionCookie(w) != nil {
		t.Fatalf("missing origin: %d", w.Code)
	}
	if w := adminLogin(h, origin, "operator", "not-the-real-password"); w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), "The username or password is incorrect.") || sessionCookie(w) != nil {
		t.Fatalf("bad password: %d %s", w.Code, w.Body.String())
	}
	req := httptest.NewRequest(http.MethodPost, "/admin/login", strings.NewReader("username=operator&password=wrong-password-value"))
	req.Header.Set("Origin", origin)
	req.Header.Set("Accept-Language", "pl-PL,en;q=0.8")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	polishFail := httptest.NewRecorder()
	h.ServeHTTP(polishFail, req)
	if polishFail.Code != http.StatusUnauthorized || !strings.Contains(polishFail.Body.String(), "Login lub hasło jest nieprawidłowe.") {
		t.Fatalf("polish failure: %d %s", polishFail.Code, polishFail.Body.String())
	}
	for range 3 {
		if w := adminLogin(h, origin, "operator", "still-wrong-password"); w.Code != http.StatusUnauthorized {
			t.Fatalf("failure: %d", w.Code)
		}
	}
	if w := adminLogin(h, origin, "operator", "correct-horse-battery"); w.Code != http.StatusUnauthorized || sessionCookie(w) != nil {
		t.Fatalf("locked correct password: %d", w.Code)
	}
	current = current.Add(15 * time.Minute)
	ok := adminLogin(h, origin, "operator", "correct-horse-battery")
	cookie := sessionCookie(ok)
	if ok.Code != http.StatusSeeOther || ok.Header().Get("Location") != "/admin" || cookie == nil || !cookie.HttpOnly || !cookie.Secure || cookie.SameSite != http.SameSiteStrictMode || cookie.Path != "/admin" || cookie.Value == "" {
		t.Fatalf("login: %d location %s cookie %+v", ok.Code, ok.Header().Get("Location"), cookie)
	}
	if w := withSession(h, http.MethodGet, "/admin/login", cookie.Value); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/admin" {
		t.Fatalf("logged-in login page: %d %s", w.Code, w.Header().Get("Location"))
	}

	ciphertext := bytes.Repeat([]byte{0x5a}, 17)
	nonce := bytes.Repeat([]byte{0xb2}, 12)
	openToken := bytes.Repeat([]byte{0xc3}, 32)
	openCode := nextCode()
	if w := post(h, "/api/notes", noteBody(t, openCode, ciphertext, nonce, openToken, 3600, 0)); w.Code != http.StatusCreated {
		t.Fatalf("open note: %d %s", w.Code, w.Body.String())
	}
	passToken := bytes.Repeat([]byte{0xd4}, 32)
	passCode := nextCode()
	if w := post(h, "/api/notes", noteBody(t, passCode, ciphertext, nonce, passToken, 604800, 1)); w.Code != http.StatusCreated {
		t.Fatalf("password note: %d %s", w.Code, w.Body.String())
	}
	if w := post(h, "/api/notes/"+openCode+"/consume", `{"read_token":"`+enc(openToken)+`"}`); w.Code != http.StatusOK {
		t.Fatalf("consume: %d %s", w.Code, w.Body.String())
	}
	page := withSession(h, http.MethodGet, "/admin", cookie.Value)
	body := page.Body.String()
	if page.Code != http.StatusOK || !strings.Contains(body, `id="creation-stats" data-today="2" data-today-open="1" data-today-password="1" data-active-notes="1" data-active-bytes="17"`) {
		t.Fatalf("dashboard: %d %s", page.Code, body)
	}
	if strings.Contains(body, enc(ciphertext)) || strings.Contains(body, openCode) || strings.Contains(body, passCode) || strings.Contains(body, enc(openToken)) || strings.Contains(body, enc(passToken)) || strings.Contains(body, "link_secret") {
		t.Fatal("dashboard exposed note material")
	}
	if w := withSession(h, http.MethodPost, "/admin/logout", cookie.Value); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/admin/login" || sessionCookie(w) == nil || sessionCookie(w).MaxAge >= 0 {
		t.Fatalf("logout: %d %s cookie %+v", w.Code, w.Header().Get("Location"), sessionCookie(w))
	}
	if w := withSession(h, http.MethodGet, "/admin", cookie.Value); w.Code != http.StatusSeeOther {
		t.Fatalf("session after logout: %d", w.Code)
	}
	if w := request(h, http.MethodGet, "/admin/missing", "", "", ""); w.Code != http.StatusNotFound {
		t.Fatalf("unknown admin path: %d", w.Code)
	}
}

func TestAdminCookieIsInsecureOnHTTP(t *testing.T) {
	h := setupAdmin(t, "http://localhost:8080")
	w := adminLogin(h, "http://localhost:8080", "operator", "correct-horse-battery")
	cookie := sessionCookie(w)
	if w.Code != http.StatusSeeOther || cookie == nil || cookie.Secure || !cookie.HttpOnly {
		t.Fatalf("local cookie: %d %+v", w.Code, cookie)
	}
}

func noteBody(t *testing.T, code string, ciphertext, nonce, token []byte, ttl int64, flags byte) string {
	t.Helper()
	hash := sha256.Sum256(token)
	idHash := sha256.Sum256([]byte(code))
	b, err := json.Marshal(map[string]any{
		"ciphertext": enc(ciphertext), "nonce": enc(nonce), "ttl": ttl, "read_token_hash": enc(hash[:]),
		"id_hash": enc(idHash[:]), "link_secret": enc(testSecret(flags)),
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func mapsClone(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

func fileFrame(t *testing.T, code string, meta, nonce, fileNonce, token []byte, fileSize int, raw []byte, ttl int64) []byte {
	t.Helper()
	hash := sha256.Sum256(token)
	idHash := sha256.Sum256([]byte(code))
	header, err := json.Marshal(map[string]any{
		"ciphertext": enc(meta), "nonce": enc(nonce), "file_nonce": enc(fileNonce), "file_size": fileSize,
		"ttl": ttl, "read_token_hash": enc(hash[:]), "id_hash": enc(idHash[:]), "link_secret": enc(testSecret(0)),
	})
	if err != nil {
		t.Fatal(err)
	}
	frame := make([]byte, 4+len(header)+len(raw))
	binary.BigEndian.PutUint32(frame[:4], uint32(len(header)))
	copy(frame[4:], header)
	copy(frame[4+len(header):], raw)
	return frame
}

type neverEnding struct{ b byte }

func (n neverEnding) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = n.b
	}
	return len(p), nil
}

func TestFileUploadAndConsume(t *testing.T) {
	handler, dir := setupIn(t, 10, 1_000_000)
	code := nextCode()
	token := bytes.Repeat([]byte{0x55}, 32)
	meta := bytes.Repeat([]byte{0x71}, 17)
	nonce := bytes.Repeat([]byte{0x34}, 12)
	fileNonce := bytes.Repeat([]byte{0x56}, 12)
	raw := bytes.Repeat([]byte{0xcd}, 32)
	frame := fileFrame(t, code, meta, nonce, fileNonce, token, len(raw), raw, 3600)
	created := request(handler, "POST", "/api/files", string(frame), origin, "application/vnd.s4cred.upload")
	var createdBody map[string]any
	if err := json.Unmarshal(created.Body.Bytes(), &createdBody); err != nil || created.Code != 201 || createdBody["ok"] != true {
		t.Fatalf("create: %d %s %v", created.Code, created.Body.String(), err)
	}
	disk, err := os.ReadFile(filepath.Join(dir, "notes.db"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(disk, []byte("report.pdf")) || bytes.Contains(created.Body.Bytes(), []byte("report.pdf")) {
		t.Fatal("filename appeared in storage or the response")
	}
	material := post(handler, "/api/notes/"+code+"/material", "{}")
	if material.Code != 200 || !strings.Contains(material.Body.String(), enc(meta)) {
		t.Fatalf("material: %d %s", material.Code, material.Body.String())
	}
	if again := post(handler, "/api/notes/"+code+"/material", "{}"); again.Code != 200 {
		t.Fatalf("second material: %d", again.Code)
	}
	early := post(handler, "/api/notes/"+code+"/consume", `{"read_token":"`+enc(token)+`"}`)
	if early.Code != 404 {
		t.Fatalf("consume without accept_file: %d", early.Code)
	}
	if again := post(handler, "/api/notes/"+code+"/material", "{}"); again.Code != 200 {
		t.Fatal("accept_file false consumed the file")
	}
	body, _ := json.Marshal(map[string]any{"read_token": enc(token), "accept_file": true})
	got := post(handler, "/api/notes/"+code+"/consume", string(body))
	if got.Code != 200 || got.Header().Get("Content-Type") != "application/vnd.s4cred.payload" || got.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("payload: %d %s", got.Code, got.Header().Get("Content-Type"))
	}
	if !bytes.HasSuffix(got.Body.Bytes(), raw) {
		t.Fatal("payload tail is not the ciphertext")
	}
	if second := post(handler, "/api/notes/"+code+"/consume", string(body)); second.Code != 404 {
		t.Fatalf("second consume: %d", second.Code)
	}
	text := post(handler, "/api/notes", createBody(t, meta, nonce, token, 3600))
	if text.Code != 201 {
		t.Fatalf("text create: %d %s", text.Code, text.Body.String())
	}
}

func TestFileUploadRejects(t *testing.T) {
	handler, _ := setupIn(t, 10, 1_000_000)
	token := bytes.Repeat([]byte{0x55}, 32)
	meta := bytes.Repeat([]byte{0x71}, 17)
	nonce := bytes.Repeat([]byte{0x34}, 12)
	fileNonce := bytes.Repeat([]byte{0x56}, 12)
	raw := bytes.Repeat([]byte{0xcd}, 32)
	valid := fileFrame(t, nextCode(), meta, nonce, fileNonce, token, len(raw), raw, 3600)
	header8193 := make([]byte, 4+8193)
	binary.BigEndian.PutUint32(header8193[:4], 8193)
	shortTail := fileFrame(t, nextCode(), meta, nonce, fileNonce, token, 32, bytes.Repeat([]byte{0xcd}, 31), 3600)
	extra := append(append([]byte(nil), valid...), 0xff)
	equal := fileFrame(t, nextCode(), meta, nonce, nonce, token, len(raw), raw, 3600)
	cases := []struct {
		name, originValue, contentType string
		body                           []byte
		status                         int
	}{
		{name: "no origin", contentType: "application/vnd.s4cred.upload", body: valid, status: 403},
		{name: "json content type", originValue: origin, contentType: "application/json", body: valid, status: 400},
		{name: "header length 8193", originValue: origin, contentType: "application/vnd.s4cred.upload", body: header8193, status: 400},
		{name: "short tail", originValue: origin, contentType: "application/vnd.s4cred.upload", body: shortTail, status: 400},
		{name: "extra byte", originValue: origin, contentType: "application/vnd.s4cred.upload", body: extra, status: 400},
		{name: "equal nonces", originValue: origin, contentType: "application/vnd.s4cred.upload", body: equal, status: 400},
		{name: "body cap", originValue: origin, contentType: "application/vnd.s4cred.upload", body: bytes.Repeat([]byte{0x61}, 33_562_645), status: 413},
	}
	for _, tc := range cases {
		w := request(handler, "POST", "/api/files", string(tc.body), tc.originValue, tc.contentType)
		if w.Code != tc.status {
			t.Errorf("%s: got %d, want %d (%s)", tc.name, w.Code, tc.status, w.Body.String())
		}
	}
}

func TestFileRoundTripAtLimit(t *testing.T) {
	handler, _ := setupIn(t, 4, 40_000_000)
	code := nextCode()
	token := bytes.Repeat([]byte{0x55}, 32)
	meta := bytes.Repeat([]byte{0x71}, 17)
	nonce := bytes.Repeat([]byte{0x34}, 12)
	fileNonce := bytes.Repeat([]byte{0x56}, 12)
	const fileSize = 33_554_448
	prefix := fileFrame(t, code, meta, nonce, fileNonce, token, fileSize, nil, 3600)
	frame := make([]byte, len(prefix)+fileSize)
	copy(frame, prefix)
	if _, err := io.ReadFull(io.LimitReader(neverEnding{0xab}, fileSize), frame[len(prefix):]); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/api/files", bytes.NewReader(frame))
	req.Header.Set("Origin", origin)
	req.Header.Set("Content-Type", "application/vnd.s4cred.upload")
	created := httptest.NewRecorder()
	handler.ServeHTTP(created, req)
	var createdBody map[string]any
	if err := json.Unmarshal(created.Body.Bytes(), &createdBody); err != nil || created.Code != 201 || createdBody["ok"] != true {
		t.Fatalf("create: %d %s %v", created.Code, created.Body.String(), err)
	}
	body, err := json.Marshal(map[string]any{"read_token": enc(token), "accept_file": true})
	if err != nil {
		t.Fatal(err)
	}
	got := post(handler, "/api/notes/"+code+"/consume", string(body))
	if got.Code != 200 {
		t.Fatalf("consume: %d %s", got.Code, got.Body.String())
	}
	payload := bytes.NewReader(got.Body.Bytes())
	var lenBuf [4]byte
	if _, err := io.ReadFull(payload, lenBuf[:]); err != nil {
		t.Fatal(err)
	}
	jsonLen := binary.BigEndian.Uint32(lenBuf[:])
	if _, err := io.CopyN(io.Discard, payload, int64(jsonLen)); err != nil {
		t.Fatal(err)
	}
	n, err := io.Copy(io.Discard, payload)
	if err != nil {
		t.Fatal(err)
	}
	if n != fileSize {
		t.Fatalf("ciphertext bytes = %d, want %d", n, fileSize)
	}
	wantLen := fmt.Sprintf("%d", 4+int(jsonLen)+fileSize)
	if got.Header().Get("Content-Length") != wantLen {
		t.Fatalf("Content-Length = %q, want %s", got.Header().Get("Content-Length"), wantLen)
	}
}
