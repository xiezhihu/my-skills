package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestNewDefaultAddress(t *testing.T) {
	s := testStore(t)
	value, err := s.Resolve(false)
	if err != nil || value.APIURL != "https://apinebula.ai/v1" {
		t.Fatal("wrong first-run default", value.APIURL, err)
	}
	if endpoint(defaultAPIURL, "generations") != "https://apinebula.ai/v1/images/generations" {
		t.Fatal("duplicated API version")
	}
}

func TestSavedKeyRevealRequiresLocalExplicitAction(t *testing.T) {
	s := testStore(t)
	if err := s.Save("https://example.com", "synthetic-reveal-test-key"); err != nil {
		t.Fatal(err)
	}
	ui := &configurationServer{store: s, host: "127.0.0.1:23456", token: randomID(), shutdown: func() {}}
	origin := "http://" + ui.host
	for _, request := range []struct{ method, token, origin string }{
		{"GET", ui.token, origin}, {"POST", "wrong", origin}, {"POST", ui.token, "https://other.example"}, {"POST", ui.token, ""},
	} {
		w := apiRequest(ui, request.method, "/api/reveal-key", `{}`, request.token, request.origin)
		if w.Code < 400 || strings.Contains(w.Body.String(), "synthetic-reveal-test-key") {
			t.Fatal("unsafe key reveal", w.Code)
		}
	}
	for _, path := range []string{"/", "/api/status"} {
		w := apiRequest(ui, "GET", path, "", ui.token, origin)
		if strings.Contains(w.Body.String(), "synthetic-reveal-test-key") {
			t.Fatal("key exposed before explicit reveal")
		}
	}
	w := apiRequest(ui, "POST", "/api/reveal-key", `{}`, ui.token, origin)
	var value map[string]string
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &value) != nil || value["api_key"] != "synthetic-reveal-test-key" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("explicit local reveal failed")
	}
	status := apiRequest(ui, "GET", "/api/status", "", ui.token, origin)
	if strings.Contains(status.Body.String(), "synthetic-reveal-test-key") {
		t.Fatal("revealing changed status redaction")
	}
}

func TestAutomaticImageModelSelection(t *testing.T) {
	for _, test := range []struct {
		name, body, want string
		status           int
	}{
		{"both", `{"data":[{"id":"gpt-image-2"},{"id":"gpt-image-2.5"}]}`, preferredModel, 200},
		{"preferred-only", `{"data":[{"id":"gpt-image-2.5"}]}`, preferredModel, 200},
		{"legacy-only", `{"data":[{"id":"gpt-image-2"}]}`, defaultModel, 200},
		{"new-version-only", `{"data":[{"id":"gpt-image-2.6"}]}`, "gpt-image-2.6", 200},
		{"older-version-only", `{"data":[{"id":"gpt-image-1"}]}`, "gpt-image-1", 200},
		{"variant-only", `{"data":[{"id":"gpt-image-1-mini"}]}`, "gpt-image-1-mini", 200},
		{"family-name", `{"data":[{"id":"gpt-image"}]}`, "gpt-image", 200},
		{"preferred-with-new-version", `{"data":[{"id":"gpt-image-2.6"},{"id":"gpt-image-2.5"}]}`, preferredModel, 200},
		{"legacy-with-older-version", `{"data":[{"id":"gpt-image-1"},{"id":"gpt-image-2"}]}`, defaultModel, 200},
		{"other-models-ordered", `{"data":[{"id":"gpt-image-2.6"},{"id":"gpt-image-1-mini"},{"id":"chat-model"}]}`, "gpt-image-1-mini", 200},
		{"other-models-reversed", `{"data":[{"id":"gpt-image-1-mini"},{"id":"gpt-image-2.6"}]}`, "gpt-image-1-mini", 200},
		{"unrelated-prefix", `{"data":[{"id":"gpt-imagery"}]}`, defaultModel, 200},
		{"hidden", `{"data":[]}`, defaultModel, 200},
		{"unsupported", "", defaultModel, 404},
		{"unauthorized", "", defaultModel, 401},
		{"bad-json", `<html>not an API</html>`, defaultModel, 200},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.Method != "GET" || r.URL.Path != "/v1/models" {
					t.Error("discovery called a paid image endpoint")
				}
				w.WriteHeader(test.status)
				_, _ = io.WriteString(w, test.body)
			}))
			defer provider.Close()
			selector := &imageModelSelector{}
			config := settings{APIURL: provider.URL + "/v1", APIKey: "synthetic-model-key"}
			for range 2 {
				if model := selector.Select(context.Background(), config, "auto", false, time.Second); model != test.want {
					t.Fatal("wrong automatic model", model)
				}
			}
			if calls != 1 {
				t.Fatal("selector did not reuse discovery", calls)
			}
			if model := selector.Select(context.Background(), config, "gpt-image-2", false, time.Second); model != defaultModel || calls != 1 {
				t.Fatal("explicit override ignored")
			}
			config.APIKey = "different-synthetic-key"
			_ = selector.Select(context.Background(), config, "auto", false, time.Second)
			if calls != 2 {
				t.Fatal("discovery reused across different credentials")
			}
		})
	}
}

func TestModelDryRunAndCanceledDiscovery(t *testing.T) {
	calls := 0
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls++ }))
	defer provider.Close()
	config := settings{APIURL: provider.URL + "/v1", APIKey: "synthetic-key"}
	selector := &imageModelSelector{}
	if selector.Select(context.Background(), config, "auto", true, time.Second) != defaultModel || calls != 0 {
		t.Fatal("dry-run made network requests")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if (&imageModelSelector{}).Select(ctx, config, "auto", false, time.Second) != defaultModel {
		t.Fatal("unavailable discovery blocked fallback")
	}
}

func TestListedModelReachesGenerationEditAndBatch(t *testing.T) {
	for _, wantModel := range []string{preferredModel, "gpt-image-2.6"} {
		t.Run(wantModel, func(t *testing.T) {
			// Isolate the runtime configuration lookup on every supported platform.
			t.Setenv("APPDATA", t.TempDir())
			t.Setenv("HOME", t.TempDir())
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			if runtime.GOOS == "windows" {
				t.Setenv("USERPROFILE", t.TempDir())
			}
			var probes, images atomic.Int32
			image := base64.StdEncoding.EncodeToString([]byte("\x89PNG\r\n\x1a\n"))
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "GET" && r.URL.Path == "/v1/models" {
					probes.Add(1)
					_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": wantModel}}})
					return
				}
				images.Add(1)
				model := ""
				if r.URL.Path == "/v1/images/edits" {
					if err := r.ParseMultipartForm(1024 * 1024); err != nil {
						t.Error(err)
						return
					}
					defer r.MultipartForm.RemoveAll()
					model = r.FormValue("model")
				} else if r.URL.Path == "/v1/images/generations" {
					var payload map[string]any
					_ = json.NewDecoder(r.Body).Decode(&payload)
					model, _ = payload["model"].(string)
				} else {
					t.Error("unexpected image endpoint", r.URL.Path)
				}
				if model != wantModel {
					t.Error("listed model did not reach image endpoint", model)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"b64_json": image}}})
			}))
			defer provider.Close()
			t.Setenv("CODEX_API_URL", provider.URL)
			t.Setenv("CODEX_API_KEY", "synthetic-generation-key")
			args := commonArgs{model: "auto", size: defaultSize, quality: defaultQuality, n: 1, outDir: t.TempDir(), maxAttempts: 1, timeout: time.Second}
			result, err := generate("model-test", "generation.png", args)
			if err != nil || result["model"] != wantModel {
				t.Fatal("wrong reported generation model", err)
			}
			input := filepath.Join(t.TempDir(), "input.png")
			_ = os.WriteFile(input, []byte("test-input"), 0600)
			result, err = edit("model-test", []string{input}, "", "edit.png", args)
			if err != nil || result["model"] != wantModel {
				t.Fatal("wrong reported edit model", err)
			}
			before := probes.Load()
			jobs := filepath.Join(t.TempDir(), "jobs.jsonl")
			_ = os.WriteFile(jobs, []byte("{\"prompt\":\"one\",\"out\":\"one.png\"}\n{\"prompt\":\"two\",\"out\":\"two.png\"}\n"), 0600)
			if err := runBatch([]string{"--input", jobs, "--out-dir", t.TempDir(), "--concurrency", "2"}); err != nil {
				t.Fatal(err)
			}
			if probes.Load()-before != 1 || images.Load() != 4 {
				t.Fatal("batch should share model discovery", probes.Load()-before, images.Load())
			}
			args.dryRun = true
			result, err = generate("model-test", "dry.png", args)
			if err != nil || result["model_selection"] != "auto" || images.Load() != 4 || probes.Load() != before+1 {
				t.Fatal("dry-run contacted the service or omitted auto-selection state")
			}
		})
	}
}

func TestConfiguredModelPriorityAndRevalidation(t *testing.T) {
	var probes, images atomic.Int32
	var listingStatus atomic.Int32
	listingStatus.Store(200)
	const savedModel = "gpt-image-1-mini"
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			probes.Add(1)
			if status := listingStatus.Load(); status != 200 {
				w.WriteHeader(int(status))
				return
			}
			_, _ = io.WriteString(w, `{"data":[{"id":"gpt-image-2.5"},{"id":"gpt-image-1-mini"}]}`)
		case "/v1/images/generations":
			images.Add(1)
			_, _ = io.WriteString(w, `{"data":[{"b64_json":"iVBORw0KGgo="}]}`)
		default:
			t.Error("收到意外的请求", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer provider.Close()
	config := settings{APIURL: provider.URL + "/v1", APIKey: "fake-priority-test-key", ModelMode: modelModeListed, Model: savedModel}
	resolve := func(bool) (settings, error) { return config, nil }
	tests := []struct {
		name, want     string
		flags          []string
		dryRun         bool
		probes, images int32
	}{
		{name: "沿用中转", want: savedModel, probes: 1, images: 1},
		{name: "显式覆盖", flags: []string{"--model", "vendor/override"}, want: "vendor/override", images: 1},
		{name: "显式自动", flags: []string{"--model", modelModeAuto}, want: preferredModel, probes: 1, images: 1},
		{name: "列表模型试运行", want: savedModel, dryRun: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var args commonArgs
			if err := parseCommon(flag.NewFlagSet("generate", flag.ContinueOnError), tt.flags, &args); err != nil {
				t.Fatal(err)
			}
			args.outDir = t.TempDir()
			args.dryRun = tt.dryRun
			beforeProbes, beforeImages := probes.Load(), images.Load()
			result, err := generateWithSettings("模型优先级", "image.png", args, resolve)
			if err != nil {
				t.Fatal(err)
			}
			picked := result["model"]
			if tt.dryRun {
				picked = result["payload"].(map[string]any)["model"]
			}
			if picked != tt.want || probes.Load()-beforeProbes != tt.probes || images.Load()-beforeImages != tt.images {
				t.Fatalf("模型=%v，列表查询=%d，图片请求=%d", picked, probes.Load()-beforeProbes, images.Load()-beforeImages)
			}
		})
	}
	for _, unavailable := range []struct {
		status int32
		model  string
	}{
		{200, "gpt-image-retired"},
		{503, savedModel},
	} {
		listingStatus.Store(unavailable.status)
		config.Model = unavailable.model
		args := commonArgs{modelSelector: &imageModelSelector{}, outDir: t.TempDir(), n: 1, size: defaultSize, quality: defaultQuality, timeout: time.Second, maxAttempts: 1}
		beforeProbes, beforeImages := probes.Load(), images.Load()
		for range 2 {
			if _, err := generateWithSettings("模型失效", "blocked.png", args, resolve); err == nil || !strings.Contains(err.Error(), "重新拉取") {
				t.Fatalf("没有提示重选模型：%v", err)
			}
		}
		if probes.Load()-beforeProbes != 1 || images.Load() != beforeImages {
			t.Fatal("失效的模型被重复查询或发送了图片请求")
		}
	}
}

func TestManualModelRejectionDoesNotFallback(t *testing.T) {
	var calls atomic.Int32
	const model = "vendor/hidden-image"
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/images/generations" {
			t.Error("手填模式请求了错误的接口", r.Method, r.URL.Path)
		}
		var request struct{ Model string }
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.Model != model {
			t.Error("请求没有使用手填的模型 ID", request.Model, err)
		}
		calls.Add(1)
		w.WriteHeader(http.StatusForbidden)
	}))
	defer provider.Close()
	config := settings{APIURL: provider.URL + "/v1", APIKey: "fake-manual-key", ModelMode: modelModeManual, Model: model}
	args := commonArgs{outDir: t.TempDir(), n: 1, size: defaultSize, quality: defaultQuality, timeout: time.Second, maxAttempts: 3}
	_, err := generateWithSettings("测试手填模型", "image.png", args, func(bool) (settings, error) { return config, nil })
	if err == nil || !strings.Contains(err.Error(), "手填模型") || calls.Load() != 1 {
		t.Fatalf("手填模型遭拒后未正确停止：%v，请求次数=%d", err, calls.Load())
	}
}

func TestImageHTTPErrorClassifiesModelRejection(t *testing.T) {
	const reflectedKey = "fake-reflected-key"
	const modelError = `{"error":{"code":"model_not_found","message":"` + reflectedKey + `"}}`
	for _, tt := range []struct {
		name, body string
		status     int
		rejected   bool
	}{
		{"访问拒绝", reflectedKey, http.StatusForbidden, true},
		{"接口未找到", reflectedKey, http.StatusNotFound, true},
		{"明确的模型错误码", modelError, http.StatusBadRequest, true},
		{"明确的模型验证错误", `{"error":{"code":"unsupported_model"}}`, http.StatusUnprocessableEntity, true},
		{"普通参数错误", `{"error":{"code":"invalid_size","message":"model_not_found ` + reflectedKey + `"}}`, http.StatusBadRequest, false},
		{"普通验证错误", reflectedKey, http.StatusUnprocessableEntity, false},
		{"临时限流", modelError, http.StatusTooManyRequests, false},
		{"临时服务错误", modelError, http.StatusServiceUnavailable, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			}))
			defer provider.Close()
			_, err := doRequest(provider.Client(), func() (*http.Request, error) {
				return http.NewRequest(http.MethodPost, provider.URL, nil)
			}, 1)
			var responseErr imageHTTPError
			if !errors.As(err, &responseErr) || responseErr.status != tt.status ||
				responseErr.modelRejected != tt.rejected || strings.Contains(err.Error(), reflectedKey) {
				t.Fatalf("响应分类或密钥保护不符合预期：%v", err)
			}
		})
	}
}

func TestManualRejectionDoesNotCancelInFlightBatchRequest(t *testing.T) {
	started := make(chan struct{})
	finish := make(chan struct{}, 1)
	var calls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var input struct{ Prompt string }
		if json.NewDecoder(r.Body).Decode(&input) != nil {
			t.Error("收到无法解析的图片请求")
			http.Error(w, "", http.StatusBadRequest)
			return
		}
		switch input.Prompt {
		case "在途任务":
			close(started)
			<-finish
			_, _ = io.WriteString(w, `{"data":[{"b64_json":"iVBORw0KGgo="}]}`)
		case "被拒任务":
			w.WriteHeader(http.StatusForbidden)
		default:
			t.Error("未发送的继承任务不应到达图片接口")
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer provider.Close()
	config := settings{APIURL: provider.URL + "/v1", APIKey: "fake-in-flight-key", ModelMode: modelModeManual, Model: "vendor/manual"}
	resolve := func(bool) (settings, error) { return config, nil }
	args := commonArgs{
		batchManualModelRejected: &atomic.Bool{}, outDir: t.TempDir(), n: 1,
		size: defaultSize, quality: defaultQuality, timeout: 5 * time.Second, maxAttempts: 1,
	}
	done := make(chan struct{})
	defer func() {
		close(finish)
		<-done
	}()
	var inFlightErr error
	go func() {
		defer close(done)
		_, inFlightErr = generateWithSettings("在途任务", "in-flight.png", args, resolve)
	}()
	select {
	case <-started:
	case <-time.After(args.timeout):
		t.Fatal("在途测试请求未到达图片接口")
	}
	if _, err := generateWithSettings("被拒任务", "refused.png", args, resolve); err == nil {
		t.Fatal("图片接口拒绝后没有返回错误")
	}
	if _, err := generateWithSettings("后续任务", "skipped.png", args, resolve); err == nil || !strings.Contains(err.Error(), "未发送") {
		t.Fatalf("后续继承任务未提示阻止：%v", err)
	}
	finish <- struct{}{}
	<-done
	if inFlightErr != nil || calls.Load() != 2 {
		t.Fatalf("在途任务未完成或有额外请求：%v，请求次数=%d", inFlightErr, calls.Load())
	}
}
