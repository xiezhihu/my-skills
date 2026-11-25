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

func TestBatchSkipsRejectedManualModelAndKeepsExplicitOverride(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("此集成测试使用 Windows 系统加密")
	}
	t.Setenv("APPDATA", t.TempDir())
	t.Setenv("CODEX_API_KEY", "")
	t.Setenv("CODEX_API_URL", "")
	store, err := defaultConfigStore()
	if err != nil {
		t.Fatal(err)
	}

	const credential = "fake-batch-manual-key"
	mode, model := modelModeManual, "vendor/manual"
	var images atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+credential {
			t.Error("图片中转未收到对应凭据")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/v1/models" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/v1/images/generations" {
			t.Error("图片中转收到意外接口请求", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		images.Add(1)
		var input struct{ Model, Prompt string }
		if json.NewDecoder(r.Body).Decode(&input) != nil {
			t.Error("图片中转收到无法解析的请求")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		wantModel := model
		if input.Prompt == "本次覆盖" {
			wantModel = "vendor/override"
		}
		if input.Model != wantModel {
			t.Error("图片请求没有使用任务指定的模型", input.Model)
		}
		switch input.Prompt {
		case "临时故障":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "普通参数错误":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"code":"invalid_size"}}`)
		case "明确的模型错误":
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = io.WriteString(w, `{"error":{"code":"model_not_found","message":"`+credential+`"}}`)
		case "本次覆盖":
			_, _ = io.WriteString(w, `{"data":[{"b64_json":"iVBORw0KGgo="}]}`)
		default:
			t.Error("不应发送此任务的图片请求", input.Prompt)
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer provider.Close()

	profile := store.saveProfile(context.Background(), profileInput{
		Name: "手填模型中转", APIURL: provider.URL, APIKey: credential,
		ModelMode: &mode, Model: &model, ConfirmUnverified: true,
	})
	if !profile.Saved {
		t.Fatal("未保存手填模型", profile.Message)
	}
	outDir := t.TempDir()
	input := filepath.Join(outDir, "jobs.jsonl")
	jobs := `{"prompt":"本地参数错误","n":-1,"out":"invalid.png"}
{"prompt":"临时故障","out":"temporary.png"}
{"prompt":"普通参数错误","out":"parameters.png"}
{"prompt":"明确的模型错误","out":"rejected.png"}
{"prompt":"跳过的继承任务","out":"skipped.png"}
{"prompt":"本次覆盖","model":"vendor/override","out":"override.png"}
`
	if err := os.WriteFile(input, []byte(jobs), 0600); err != nil {
		t.Fatal(err)
	}
	if err := runBatch([]string{"--input", input, "--out-dir", outDir, "--concurrency", "1", "--max-attempts", "1", "--timeout", "5"}); err == nil {
		t.Fatal("批次含失败的任务却返回了成功")
	}
	if got := images.Load(); got != 4 {
		t.Fatalf("只有三项正常派发的继承任务和显式覆盖应该调用图片接口，实际请求 %d 次", got)
	}
	if _, err := os.Stat(filepath.Join(outDir, "override.png")); err != nil {
		t.Fatal("显式覆盖的任务未成功生成图片", err)
	}
	if _, err := os.Stat(filepath.Join(outDir, "skipped.png")); !os.IsNotExist(err) {
		t.Fatal("跳过的任务生成了输出文件")
	}
}
