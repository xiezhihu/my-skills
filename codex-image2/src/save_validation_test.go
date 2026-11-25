package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
)

func TestSaveChecksPermissionsBeforeReplacingConfig(t *testing.T) {
	for _, test := range []struct {
		name, body, model    string
		status               int
		allowed, confirmable bool
	}{
		{"preferred", `{"data":[{"id":"chat-only"},{"id":"gpt-image-2.5"}]}`, preferredModel, 200, true, false},
		{"legacy", `{"data":[{"id":"gpt-image-2"}]}`, defaultModel, 200, true, false},
		{"new-version", `{"data":[{"id":"gpt-image-2.6"}]}`, "gpt-image-2.6", 200, true, false},
		{"older-version", `{"data":[{"id":"gpt-image-1"}]}`, "gpt-image-1", 200, true, false},
		{"variant", `{"data":[{"id":"gpt-image-1-mini"}]}`, "gpt-image-1-mini", 200, true, false},
		{"family-name", `{"data":[{"id":"gpt-image"}]}`, "gpt-image", 200, true, false},
		{"unrelated-prefix", `{"data":[{"id":"gpt-imagery"},{"id":"custom-gpt-image-2.6"}]}`, "", 200, false, true},
		{"no-image-access", `{"data":[{"id":"chat-only"}]}`, "", 200, false, true},
		{"empty", `{"data":[]}`, "", 200, false, true},
		{"hidden-list", "", "", 404, false, true},
		{"incompatible-list", `<html>not a model list</html>`, "", 200, false, true},
		{"invalid-key", `{"error":"candidate-secret-key"}`, "", 401, false, false},
		{"forbidden", `{"error":"candidate-secret-key"}`, "", 403, false, false},
		{"rate-limited", "", "", 429, false, false},
		{"服务端不支持请求", "", "", http.StatusNotImplemented, false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := testStore(t)
			if err := s.Save("https://old.example", "old-valid-key"); err != nil {
				t.Fatal(err)
			}
			original, _ := os.ReadFile(s.path)
			calls := 0
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.Method != "GET" || r.URL.Path != "/v1/models" {
					t.Error("save attempted a paid image request")
				}
				if r.Header.Get("Authorization") != "Bearer candidate-secret-key" {
					t.Error("wrong key used for save validation")
				}
				w.WriteHeader(test.status)
				_, _ = io.WriteString(w, test.body)
			}))
			defer provider.Close()
			ui := &configurationServer{store: s, host: "127.0.0.1:34567", token: randomID(), shutdown: func() {}}
			body := map[string]any{"api_url": provider.URL, "api_key": "candidate-secret-key"}
			data, _ := json.Marshal(body)
			w := apiRequest(ui, "POST", "/api/save", string(data), ui.token, "http://"+ui.host)
			var result connectionResult
			if json.Unmarshal(w.Body.Bytes(), &result) != nil {
				t.Fatal("invalid save response")
			}
			if result.Saved != test.allowed || result.RequiresConfirmation != test.confirmable || result.Model != test.model {
				t.Fatalf("wrong save decision: %+v", result)
			}
			if calls != 1 || strings.Contains(w.Body.String(), "candidate-secret-key") {
				t.Fatal("unsafe validation response")
			}
			if !test.allowed {
				after, _ := os.ReadFile(s.path)
				if !bytes.Equal(after, original) {
					t.Fatal("invalid or unconfirmed save replaced existing configuration")
				}
				body["confirm_unverified"] = true
				data, _ = json.Marshal(body)
				w = apiRequest(ui, "POST", "/api/save", string(data), ui.token, "http://"+ui.host)
				_ = json.Unmarshal(w.Body.Bytes(), &result)
				if result.Saved != test.confirmable {
					t.Fatal("warning confirmation bypassed a credential error or could not save an unverified service")
				}
				if !test.confirmable && w.Code != 422 {
					t.Fatal("authentication failure was not rejected")
				}
			}
			value, err := s.Resolve(true)
			if err != nil {
				t.Fatal(err)
			}
			wantKey := "old-valid-key"
			if test.allowed || test.confirmable {
				wantKey = "candidate-secret-key"
			}
			if value.APIKey != wantKey {
				t.Fatal("wrong stored credential after validation")
			}
		})
	}
}

func TestConnectionReturnsCurrentKeysModelList(t *testing.T) {
	key := "synthetic-list-secret-key"
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+key {
			t.Error("models not scoped to the submitted key")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": "chat-z"}, {"id": "gpt-image-2"}, {"id": "gpt-image-2.5"}, {"id": "chat-a"}, {"id": "gpt-image-2.6"}, {"id": "gpt-image-2.5"}, {"id": key}, {"id": "\n"}}})
	}))
	defer provider.Close()
	result := checkConnection(context.Background(), provider.URL+"/v1", key)
	if !result.OK || !result.ModelsChecked || result.Model != preferredModel {
		t.Fatal("invalid model-list result", result)
	}
	want := []string{preferredModel, defaultModel, "gpt-image-2.6", "chat-a", "chat-z"}
	if !reflect.DeepEqual(result.Models, want) {
		t.Fatal("missing, duplicated or unsafe display model IDs", result.Models)
	}
}

func TestMissingImageModelsAreWarnedWithoutClaimingUnsupported(t *testing.T) {
	for _, body := range []string{`{"data":[]}`, `{"data":[{"id":"chat-model"}]}`} {
		provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, body) }))
		result := checkConnection(context.Background(), provider.URL+"/v1", "synthetic-key")
		provider.Close()
		if result.OK || result.Level != "warning" || !result.ModelsChecked || result.Model != "" || !strings.Contains(result.Message, "gpt-image") {
			t.Fatal("missing image permissions were silently accepted", result)
		}
	}
}

func TestProfileModelListReportsDiscoveryStatus(t *testing.T) {
	const key = "fake-model-list-secret"
	for _, tt := range []struct {
		status int
		body   string
		state  string
		models []string
	}{
		{200, `{"data":[{"id":"gpt-image-2"},{"id":"chat-model"},{"id":"gpt-image-2.5"},{"id":"gpt-image-2"},{"id":"gpt-image-fake-model-list-secret"}]}`, "available", []string{preferredModel, defaultModel}},
		{200, `{"data":[{"id":"chat-model"}]}`, "empty", []string{}},
		{200, `<html>非模型列表</html>`, "unsupported", []string{}},
		{404, "", "unsupported", []string{}},
		{403, key, "error", []string{}},
		{429, "", "error", []string{}},
		{http.StatusNotImplemented, "", "error", []string{}},
		{503, "", "error", []string{}},
	} {
		t.Run(tt.state, func(t *testing.T) {
			store := testStore(t)
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/v1/models" || r.Header.Get("Authorization") != "Bearer "+key {
					t.Error("检测使用了错误的地址、密钥或请求方式")
				}
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			}))
			defer provider.Close()
			result := store.testProfile(context.Background(), profileInput{APIURL: provider.URL, APIKey: key})
			if result.OK != (tt.state == "available") || result.ModelsStatus != tt.state || !reflect.DeepEqual(result.Models, tt.models) {
				t.Fatalf("模型列表或状态不正确：%+v", result)
			}
			if result.ModelsChecked != (tt.state == "available" || tt.state == "empty") {
				t.Fatal("模型列表验证状态不正确")
			}
			data, _ := json.Marshal(result)
			if bytes.Contains(data, []byte(key)) {
				t.Fatal("检测结果回显了密钥")
			}
			if _, err := os.Stat(store.path); !os.IsNotExist(err) {
				t.Fatal("模型检测写入了配置")
			}
		})
	}
}

func TestSavingModelChoiceRequiresMatchingListOrConfirmation(t *testing.T) {
	const key = "fake-model-save-secret"
	for _, tt := range []struct {
		name, mode, model string
		providerStatus    int
		confirm           bool
		saved, needsAck   bool
	}{
		{"列表命中", modelModeListed, defaultModel, 200, false, true, false},
		{"已下架的列表模型", modelModeListed, "gpt-image-retired", 200, true, false, false},
		{"无法验证的列表模型", modelModeListed, defaultModel, 404, true, false, false},
		{"未确认手填模型", modelModeManual, "vendor/custom-image", 200, false, false, true},
		{"已确认手填模型", modelModeManual, "vendor/custom-image", 404, true, true, false},
		{"手填密钥无权访问", modelModeManual, "vendor/custom-image", 401, true, false, false},
		{"手填遇到服务端错误", modelModeManual, "vendor/custom-image", http.StatusNotImplemented, true, false, false},
		{"手填内容包含凭据", modelModeManual, key, 200, true, false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := testStore(t)
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.providerStatus)
				_, _ = io.WriteString(w, `{"data":[{"id":"gpt-image-2"}]}`)
			}))
			defer provider.Close()
			result := store.saveProfile(context.Background(), profileInput{
				Name: "待配置中转", APIURL: provider.URL, APIKey: key, ModelMode: &tt.mode,
				Model: &tt.model, ConfirmUnverified: tt.confirm,
			})
			if result.Saved != tt.saved || result.RequiresConfirmation != tt.needsAck {
				t.Fatalf("模型保存状态不正确：%+v", result)
			}
			if !tt.saved {
				if _, err := os.Stat(store.path); !os.IsNotExist(err) {
					t.Fatal("无效或未确认的模型写入了配置")
				}
				return
			}
			current, err := store.Resolve(true)
			if err != nil || current.ModelMode != tt.mode || current.Model != tt.model || current.APIKey != key {
				t.Fatal("模型或凭据未写入配置", err)
			}
			if tt.mode == modelModeManual && (result.Level != "warning" || result.OK) {
				t.Fatal("手填模型错误标记为已验证")
			}
		})
	}
}

func TestInterruptedModelListBlocksSave(t *testing.T) {
	store := testStore(t)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = io.WriteString(w, `{"data":[`)
	}))
	defer provider.Close()
	input := profileInput{
		Name: "网络错误中转", APIURL: provider.URL, APIKey: "fake-network-test-key", ConfirmUnverified: true,
	}
	if result := store.testProfile(context.Background(), input); result.ModelsStatus != "error" {
		t.Fatal("中断的模型列表被识别为可确认的警告", result.Message)
	}
	if result := store.saveProfile(context.Background(), input); result.Saved || result.RequiresConfirmation || result.Level != "error" {
		t.Fatal("网络错误未阻止保存", result.Message)
	}
	if _, err := os.Stat(store.path); !os.IsNotExist(err) {
		t.Fatal("网络错误时写入了配置")
	}
}
