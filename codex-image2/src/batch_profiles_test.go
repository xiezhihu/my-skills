package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
)

func TestBatchKeepsActiveProfileUntilNextInvocation(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("此集成测试使用 Windows 系统加密")
	}
	t.Setenv("APPDATA", t.TempDir())
	t.Setenv("CODEX_API_URL", "")
	t.Setenv("CODEX_API_KEY", "")
	store, err := defaultConfigStore()
	if err != nil {
		t.Fatal(err)
	}

	var firstCalls, secondCalls, probes atomic.Int32
	newProvider := func(key, model string, calls *atomic.Int32, onFirstImage func() error) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+key {
				t.Error("请求使用了不匹配的中转密钥")
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if r.Method == http.MethodGet && r.URL.Path == "/v1/models" {
				probes.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": preferredModel}, {"id": model}}})
				return
			}
			var request struct{ Model, Prompt string }
			err := json.NewDecoder(r.Body).Decode(&request)
			wantModel := model
			switch request.Prompt {
			case "本次自动":
				wantModel = preferredModel
			case "本次覆盖":
				wantModel = "vendor/batch-override"
			}
			if err != nil || request.Model != wantModel {
				t.Error("图片请求没有使用此任务选定的模型", request.Model, err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if r.Method != http.MethodPost || r.URL.Path != "/v1/images/generations" {
				t.Error("收到了意外的请求", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if calls.Add(1) == 1 && onFirstImage != nil {
				if err := onFirstImage(); err != nil {
					t.Error("批次中途切换中转失败", err)
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
			}
			_, _ = io.WriteString(w, `{"data":[{"b64_json":"iVBORw0KGgo="}]}`)
		}))
	}
	const firstKey = "fake-a-credential"
	const secondKey = "fake-b-credential"
	firstModel, secondModel, mode := "gpt-image-a", "gpt-image-b", modelModeListed
	secondID := make(chan string, 1)
	first := newProvider(firstKey, firstModel, &firstCalls, func() error {
		return store.activateProfile(<-secondID)
	})
	defer first.Close()
	second := newProvider(secondKey, secondModel, &secondCalls, nil)
	defer second.Close()

	firstProfile := store.saveProfile(context.Background(), profileInput{
		Name: "中转甲", APIURL: first.URL, APIKey: firstKey, ModelMode: &mode, Model: &firstModel,
	})
	if !firstProfile.Saved {
		t.Fatal("无法保存第一套中转", firstProfile.Message)
	}
	profile := store.saveProfile(context.Background(), profileInput{
		Name: "中转乙", APIURL: second.URL, APIKey: secondKey, ModelMode: &mode, Model: &secondModel,
	})
	if !profile.Saved || profile.ProfileID == "" {
		t.Fatal("无法保存第二套中转", profile.Message)
	}
	secondID <- profile.ProfileID

	outDir := t.TempDir()
	input := filepath.Join(outDir, "jobs.jsonl")
	jobs := `{"prompt":"甲","out":"first.png"}
{"prompt":"乙","out":"second.png"}
{"prompt":"本次自动","out":"auto.png","model":"auto"}
{"prompt":"本次覆盖","out":"override.png","model":"vendor/batch-override"}
`
	if err := os.WriteFile(input, []byte(jobs), 0600); err != nil {
		t.Fatal(err)
	}
	if err := runBatch([]string{"--input", input, "--out-dir", outDir, "--concurrency", "1", "--max-attempts", "1", "--timeout", "5"}); err != nil {
		t.Fatal(err)
	}
	if got := probes.Load(); got != 3 {
		t.Fatalf("两次保存加一次批次复查应查询三次模型，实际查询 %d 次", got)
	}
	if gotFirst, gotSecond := firstCalls.Load(), secondCalls.Load(); gotFirst != 4 || gotSecond != 0 {
		t.Fatalf("批次内的中转请求次数错误，甲 %d 次，乙 %d 次", gotFirst, gotSecond)
	}
	if err := runGenerate([]string{"--prompt", "丙", "--out", "next.png", "--out-dir", outDir, "--max-attempts", "1", "--timeout", "5"}); err != nil {
		t.Fatal(err)
	}
	if gotFirst, gotSecond := firstCalls.Load(), secondCalls.Load(); gotFirst != 4 || gotSecond != 1 {
		t.Fatalf("单张生图未使用切换后的中转，甲 %d 次，乙 %d 次", gotFirst, gotSecond)
	}
}
