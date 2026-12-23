package handler

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/basketikun/chatgpt2api/internal/repository"
	"github.com/basketikun/chatgpt2api/internal/service"
	"github.com/gin-gonic/gin"
)

func TestUserKeyCanBeRevealedByAdminAfterCreation(t *testing.T) {
	admin := "fixture-admin"
	const path = "/api/auth/users"
	dir := t.TempDir()
	ctx := context.Background()
	repo, err := repository.Open("sqlite:///" + filepath.Join(dir, "auth.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()

	newRouter := func() *gin.Engine {
		t.Helper()
		auth, err := service.NewAuthService(repo, admin, dir)
		if err != nil {
			t.Fatal(err)
		}
		engine := gin.New()
		handler := NewAuthHandler(auth, "test")
		handler.RegisterLogin(engine)
		handler.RegisterRoutes(engine.Group("/api", Identity(auth), Admin))
		return engine
	}
	engine := newRouter()
	send := func(method, path, key, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s %s = %d, want %d", method, path, rec.Code, want)
		}
		return rec
	}
	type response struct {
		Key   string           `json:"key"`
		Item  APIKeyResponse   `json:"item"`
		Items []APIKeyResponse `json:"items"`
	}
	decode := func(rec *httptest.ResponseRecorder) response {
		t.Helper()
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("key management response must not be cached")
		}
		var out response
		if json.Unmarshal(rec.Body.Bytes(), &out) != nil {
			t.Fatal("could not decode key management response")
		}
		return out
	}

	var firstKey string
	for _, body := range []string{
		`{"plan":["*"],"route":["web","codex"]}`,
		`{"key":"  ","plan":["*"],"route":["web","codex"]}`,
	} {
		rec := send("POST", path, admin, body, http.StatusOK)
		created := decode(rec)
		encoded, ok := strings.CutPrefix(created.Key, "sk-")
		raw, err := base64.RawURLEncoding.DecodeString(encoded)
		if !ok || err != nil || len(raw) != 32 || created.Key == firstKey {
			t.Fatal("expected a fresh generated key")
		}
		firstKey = created.Key
		if created.Item.ID == "" || !created.Item.CanReveal || len(created.Items) == 0 || strings.Count(rec.Body.String(), created.Key) != 1 {
			t.Fatal("creation must return the item and preserve the top-level key response")
		}
		stored, err := repo.APIKeyByID(ctx, created.Item.ID)
		if err != nil || stored.Key != repository.HashAPIKey(created.Key) || stored.EncryptedKey == "" || strings.Contains(stored.EncryptedKey, created.Key) {
			t.Fatal("expected a hash and an encrypted copy in storage")
		}
		secretPath := path + "/" + created.Item.ID + "/secret"
		send("POST", "/auth/login", created.Key, "", http.StatusOK)
		send("POST", "/auth/login", stored.Key, "", http.StatusUnauthorized)
		send("POST", "/auth/login", stored.EncryptedKey, "", http.StatusUnauthorized)
		send("GET", path, created.Key, "", http.StatusForbidden)
		send("GET", secretPath, created.Key, "", http.StatusForbidden)
		send("GET", secretPath, "", "", http.StatusUnauthorized)

		updated := send("POST", path+"/"+created.Item.ID, admin, `{"name":"Edited `+created.Item.ID+`","key":""}`, http.StatusOK)
		listed := send("GET", path, admin, "", http.StatusOK)
		for _, rec := range []*httptest.ResponseRecorder{updated, listed} {
			out := decode(rec)
			if out.Key != "" || strings.Contains(rec.Body.String(), created.Key) || strings.Contains(rec.Body.String(), stored.Key) || strings.Contains(rec.Body.String(), stored.EncryptedKey) {
				t.Fatal("metadata response exposed key material")
			}
		}
		if key := decode(send("GET", secretPath, admin, "", http.StatusOK)).Key; key != created.Key {
			t.Fatal("administrator did not receive the selected key")
		}
		// A new process and a different admin password still use the persisted vault key.
		admin += "-rotated"
		engine = newRouter()
		if key := decode(send("GET", secretPath, admin, "", http.StatusOK)).Key; key != created.Key {
			t.Fatal("key could not be recovered after reopening the vault")
		}
		send("POST", "/auth/login", created.Key, "", http.StatusOK)
	}

	const custom = "fixture-custom"
	customKey := decode(send("POST", path, admin, `{"key":"`+custom+`","plan":["free"],"route":["web"]}`, http.StatusOK))
	if customKey.Key != "" || !customKey.Item.CanReveal || decode(send("GET", path+"/"+customKey.Item.ID+"/secret", admin, "", http.StatusOK)).Key != custom {
		t.Fatal("custom keys are not available for on-demand copy")
	}
	send("POST", "/auth/login", custom, "", http.StatusOK)

	const legacy = "fixture-old-plaintext"
	const hashed = "fixture-old-hashed"
	for _, item := range []repository.APIKey{
		{ID: "plaintext", Name: "Old plaintext", Role: "user", Key: legacy, Enabled: true},
		{ID: "hashed", Name: "Old hash", Role: "user", Key: repository.HashAPIKey(hashed), Enabled: true},
	} {
		if err := repo.SaveAPIKey(ctx, item); err != nil {
			t.Fatal(err)
		}
	}
	rec := send("GET", path, admin, "", http.StatusOK)
	if strings.Contains(rec.Body.String(), legacy) {
		t.Fatal("key list revealed a legacy plaintext key")
	}
	if decode(send("GET", path+"/plaintext/secret", admin, "", http.StatusOK)).Key != legacy {
		t.Fatal("legacy plaintext key was not readable on demand")
	}
	send("POST", "/auth/login", hashed, "", http.StatusOK)
	send("GET", path+"/hashed/secret", admin, "", http.StatusConflict)
	restored := decode(send("POST", path+"/hashed", admin, `{"key":"`+hashed+`"}`, http.StatusOK))
	if !restored.Item.CanReveal || decode(send("GET", path+"/hashed/secret", admin, "", http.StatusOK)).Key != hashed {
		t.Fatal("re-entering the original key did not make it available for copy")
	}
	send("POST", "/auth/login", hashed, "", http.StatusOK)
	const replacement = "fixture-replacement"
	send("POST", path+"/hashed", admin, `{"key":"`+replacement+`"}`, http.StatusOK)
	send("POST", "/auth/login", hashed, "", http.StatusUnauthorized)
	send("POST", "/auth/login", replacement, "", http.StatusOK)
	if decode(send("GET", path+"/hashed/secret", admin, "", http.StatusOK)).Key != replacement {
		t.Fatal("replacement was not available for copy")
	}
}

func setupAuthTestRouter(t *testing.T) (*gin.Engine, *repository.Repository, *service.AuthService) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	dir := t.TempDir()
	repo, err := repository.Open("sqlite:///" + filepath.Join(dir, "auth.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	authSvc, err := service.NewAuthService(repo, "admin-secret", dir)
	if err != nil {
		t.Fatal(err)
	}
	engine := gin.New()
	admin := engine.Group("/api", Identity(authSvc), Admin)
	NewAuthHandler(authSvc, "test").RegisterRoutes(admin)
	return engine, repo, authSvc
}

func doAuthJSON(t *testing.T, engine *gin.Engine, method, path string, payload any) *httptest.ResponseRecorder {
	t.Helper()
	var body *bytes.Reader
	if payload == nil {
		body = bytes.NewReader(nil)
	} else {
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		body = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, body)
	req.Header.Set("Authorization", "Bearer admin-secret")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	return rec
}

func TestAuthUsersCreateUpdateLongPlansAndDynamicOptions(t *testing.T) {
	engine, repo, authSvc := setupAuthTestRouter(t)
	ctx := context.Background()

	// 号池导入 self_serve_business_prolite 及额外自定义套餐类型 edu / enterprise
	e1, e2, e3 := "biz@example.test", "edu@example.test", "ent@example.test"
	if _, _, err := repo.SaveAccounts(ctx, []repository.Account{
		{AccessToken: "tok-biz", Email: &e1, Type: "self_serve_business_prolite", Status: "正常", CreatedAt: time.Now().UTC().Format(time.RFC3339)},
		{AccessToken: "tok-edu", Email: &e2, Type: "edu", Status: "正常", CreatedAt: time.Now().UTC().Format(time.RFC3339)},
		{AccessToken: "tok-ent", Email: &e3, Type: "enterprise", Status: "正常", CreatedAt: time.Now().UTC().Format(time.RFC3339)},
	}); err != nil {
		t.Fatal(err)
	}

	// GET /api/auth/users 应动态合并内置 5 项 + 号池自定义类型（去重保序）
	listRec := doAuthJSON(t, engine, http.MethodGet, "/api/auth/users", nil)
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET status = %d body = %s", listRec.Code, listRec.Body.String())
	}
	var listResp struct {
		Items []APIKeyResponse `json:"items"`
		Plans []string         `json:"plans"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listResp); err != nil {
		t.Fatal(err)
	}
	wantInitialPlans := []string{"free", "plus", "team", "pro", "self_serve_business_prolite", "edu", "enterprise"}
	if !reflect.DeepEqual(listResp.Plans, wantInitialPlans) {
		t.Fatalf("plans = %v, want %v", listResp.Plans, wantInitialPlans)
	}

	// 创建普通密钥：传入大小写/空格/重复的 6 项（拼接后 50+ 字符，远超原 32 字符限制）
	createRec := doAuthJSON(t, engine, http.MethodPost, "/api/auth/users", map[string]any{
		"name":  "Business User",
		"key":   "user-biz-key",
		"plan":  []string{" Free ", "plus", "TEAM", "pro", "self_serve_business_prolite", "edu", "plus"},
		"route": []string{"web", "codex"},
	})
	if createRec.Code != http.StatusOK {
		t.Fatalf("POST create status = %d body = %s", createRec.Code, createRec.Body.String())
	}
	var createResp struct {
		Item  APIKeyResponse   `json:"item"`
		Items []APIKeyResponse `json:"items"`
		Plans []string         `json:"plans"`
	}
	if err := json.Unmarshal(createRec.Body.Bytes(), &createResp); err != nil {
		t.Fatal(err)
	}
	wantCreatedPlans := []string{"free", "plus", "team", "pro", "self_serve_business_prolite", "edu"}
	if !reflect.DeepEqual(createResp.Item.Plan, wantCreatedPlans) {
		t.Fatalf("created plan = %v, want %v", createResp.Item.Plan, wantCreatedPlans)
	}
	if joined := strings.Join(createResp.Item.Plan, ","); len(joined) <= 32 {
		t.Fatalf("expected joined plan length > 32, got %d (%q)", len(joined), joined)
	}

	// 验证认证回读与精确授权列表一致
	ident, err := authSvc.Authenticate(ctx, "Bearer user-biz-key", false)
	if err != nil {
		t.Fatalf("Authenticate failed: %v", err)
	}
	if !reflect.DeepEqual(ident.Plans, wantCreatedPlans) {
		t.Fatalf("identity plans = %v, want %v", ident.Plans, wantCreatedPlans)
	}

	// 更新密钥：追加自定义套餐 custom_tier_v2 并持久回读
	updatedPlans := []string{"free", "plus", "team", "pro", "self_serve_business_prolite", "edu", "custom_tier_v2"}
	updateRec := doAuthJSON(t, engine, http.MethodPost, "/api/auth/users/"+createResp.Item.ID, map[string]any{
		"plan": updatedPlans,
	})
	if updateRec.Code != http.StatusOK {
		t.Fatalf("POST update status = %d body = %s", updateRec.Code, updateRec.Body.String())
	}
	var updateResp struct {
		Item  APIKeyResponse `json:"item"`
		Plans []string       `json:"plans"`
	}
	if err := json.Unmarshal(updateRec.Body.Bytes(), &updateResp); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(updateResp.Item.Plan, updatedPlans) {
		t.Fatalf("updated plan = %v, want %v", updateResp.Item.Plan, updatedPlans)
	}
	// GET /api/auth/users 应将已有密钥中保存的 custom_tier_v2 一并纳入可选列表
	wantAfterPlans := []string{"free", "plus", "team", "pro", "self_serve_business_prolite", "edu", "enterprise", "custom_tier_v2"}
	if !reflect.DeepEqual(updateResp.Plans, wantAfterPlans) {
		t.Fatalf("updated available plans = %v, want %v", updateResp.Plans, wantAfterPlans)
	}

	// 仅切换 enabled（未传 plan）时不得清空已保存的订阅等级
	toggleRec := doAuthJSON(t, engine, http.MethodPost, "/api/auth/users/"+createResp.Item.ID, map[string]any{
		"enabled": false,
	})
	if toggleRec.Code != http.StatusOK {
		t.Fatalf("toggle status = %d body = %s", toggleRec.Code, toggleRec.Body.String())
	}
	reloaded, err := repo.APIKeyByID(ctx, createResp.Item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Enabled || reloaded.Plan != strings.Join(updatedPlans, ",") {
		t.Fatalf("unexpected reloaded key: %+v", reloaded)
	}
}

func TestAuthUsersRejectsInvalidPlans(t *testing.T) {
	engine, _, _ := setupAuthTestRouter(t)

	// 先创建一个合法密钥用于验证更新接口同样严格拦截非法 plan
	validRec := doAuthJSON(t, engine, http.MethodPost, "/api/auth/users", map[string]any{
		"name":  "Valid Key",
		"key":   "valid-user-key",
		"plan":  []string{"free"},
		"route": []string{"web"},
	})
	if validRec.Code != http.StatusOK {
		t.Fatalf("seed key failed: %d %s", validRec.Code, validRec.Body.String())
	}
	var seeded struct {
		Item APIKeyResponse `json:"item"`
	}
	if err := json.Unmarshal(validRec.Body.Bytes(), &seeded); err != nil {
		t.Fatal(err)
	}

	invalidCases := []struct {
		name  string
		plans []string
	}{
		{"empty slice", []string{}},
		{"empty string", []string{""}},
		{"blank string", []string{"   "}},
		{"contains comma", []string{"free,plus"}},
		{"contains space", []string{"business pro"}},
		{"contains special char", []string{"plus!"}},
		{"contains slash", []string{"free/pro"}},
		{"leading hyphen", []string{"-pro"}},
		{"leading underscore", []string{"_pro"}},
		{"exceeds 64 chars", []string{strings.Repeat("a", 65)}},
	}

	for _, tc := range invalidCases {
		t.Run("create_"+tc.name, func(t *testing.T) {
			rec := doAuthJSON(t, engine, http.MethodPost, "/api/auth/users", map[string]any{
				"name":  "Bad " + tc.name,
				"key":   "bad-key-" + tc.name,
				"plan":  tc.plans,
				"route": []string{"web"},
			})
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("create %s: status = %d, want 400 (body=%s)", tc.name, rec.Code, rec.Body.String())
			}
		})
		t.Run("update_"+tc.name, func(t *testing.T) {
			rec := doAuthJSON(t, engine, http.MethodPost, "/api/auth/users/"+seeded.Item.ID, map[string]any{
				"plan": tc.plans,
			})
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("update %s: status = %d, want 400 (body=%s)", tc.name, rec.Code, rec.Body.String())
			}
		})
	}
}
