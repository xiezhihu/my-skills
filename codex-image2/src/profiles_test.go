package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestLegacyProfileMigration(t *testing.T) {
	store := testStore(t)
	t.Setenv("CODEX_API_URL", "https://unused.example/v1")
	t.Setenv("CODEX_API_KEY", "fake-unused-key")
	legacyPath := filepath.Join(filepath.Dir(store.path), "config.json")
	if err := os.MkdirAll(filepath.Dir(store.path), 0700); err != nil {
		t.Fatal(err)
	}
	const legacyKey = "fake-legacy-secret"
	legacySecret, err := store.vault.Seal(legacyKey)
	if err != nil {
		t.Fatal(err)
	}
	original, err := json.Marshal(diskConfig{Version: 1, APIURL: "https://original.example/v1", Secret: legacySecret})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyPath, original, 0600); err != nil {
		t.Fatal(err)
	}
	state, err := store.listProfiles()
	if err != nil || state.ActiveID != legacyProfileID || len(state.Profiles) != 1 {
		t.Fatal("旧中转未出现在列表中", err)
	}
	current, err := store.Resolve(true)
	if err != nil || current.ProfileID != legacyProfileID || current.APIKey != legacyKey {
		t.Fatal("无法沿用原有地址和密钥", err)
	}
	if current.ModelMode != modelModeAuto || current.Model != "" || state.Profiles[0].ModelMode != modelModeAuto {
		t.Fatal("旧配置未沿用自动选模")
	}
	if _, err := os.Stat(store.path); !os.IsNotExist(err) {
		t.Fatal("只读操作不应写入新版配置")
	}
	if err := store.Save(current.APIURL, "fake-new-secret"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(legacyPath)
	if err != nil || !bytes.Equal(data, original) {
		t.Fatal("原始配置没有完整保留", err)
	}
	olderKey, err := store.vault.Open(legacySecret)
	if err != nil || olderKey != legacyKey {
		t.Fatal("原始配置引用的密钥被删除")
	}
	if err := store.removeProfile(legacyProfileID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Resolve(true); !errors.Is(err, errNotConfigured) {
		t.Fatal("删除后意外恢复旧中转或使用环境变量", err)
	}
}

func TestBrowserSaveDetectsConcurrentProfileChange(t *testing.T) {
	for _, change := range []string{"切换到另一套", "编辑同一套"} {
		t.Run(change, func(t *testing.T) {
			store := testStore(t)
			old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, `{"data":[{"id":"gpt-image-2"}]}`)
			}))
			defer old.Close()
			if err := store.Save(old.URL, "fake-old-key"); err != nil {
				t.Fatal(err)
			}
			other := store.saveProfile(context.Background(), profileInput{
				Name: "备用中转", APIURL: old.URL, APIKey: "fake-other-key",
			})
			if !other.Saved {
				t.Fatal("无法写入备用中转", other.Message)
			}
			state, err := store.Resolve(false)
			if err != nil {
				t.Fatal(err)
			}
			editDone := make(chan error, 1)
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if change == "切换到另一套" {
					editDone <- store.activateProfile(other.ProfileID)
				} else {
					editDone <- store.Save(old.URL, "fake-replacement-key")
				}
				_, _ = io.WriteString(w, `{"data":[{"id":"gpt-image-2"}]}`)
			}))
			defer provider.Close()
			ui := &configurationServer{store: store, host: "127.0.0.1:45678", token: randomID()}
			body, _ := json.Marshal(map[string]string{
				"api_url": provider.URL, "api_key": "fake-stale-key", "profile_id": state.ProfileID, "profile_revision": state.ProfileRevision,
			})
			response := apiRequest(ui, "POST", "/api/save", string(body), ui.token, "http://"+ui.host)
			if response.Code != http.StatusConflict {
				t.Fatalf("过期表单未被拒绝，HTTP %d", response.Code)
			}
			if err := <-editDone; err != nil {
				t.Fatal(err)
			}
			current, err := store.Resolve(true)
			if err != nil || current.APIKey == "fake-stale-key" || strings.Contains(response.Body.String(), "fake-stale-key") {
				t.Fatal("过期表单覆盖了新配置或响应暴露密钥")
			}
		})
	}
}

func TestConcurrentProfileSavesKeepAllRecords(t *testing.T) {
	store := testStore(t)
	var probes atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		probes.Add(1)
		_, _ = io.WriteString(w, `{"data":[{"id":"gpt-image-2"}]}`)
	}))
	defer provider.Close()
	const count = 8
	var jobs sync.WaitGroup
	for range count {
		jobs.Go(func() {
			result := store.saveProfile(context.Background(), profileInput{
				Name: "并行测试", APIURL: provider.URL, APIKey: "fake-concurrent-key",
			})
			if !result.Saved {
				t.Error("并行保存失败", result.Message)
			}
		})
	}
	jobs.Wait()
	state, err := store.listProfiles()
	if err != nil || len(state.Profiles) != count || state.ActiveID == "" || probes.Load() != count {
		t.Fatal("并行保存遗漏记录，或进行重复验证", err)
	}
	data, _ := json.Marshal(state)
	if bytes.Contains(data, []byte("fake-concurrent-key")) || bytes.Contains(data, []byte("test-vault")) {
		t.Fatal("列表包含密钥内容或存储引用")
	}
}

func TestProfileModelChoicesFollowRelay(t *testing.T) {
	store := testStore(t)
	const (
		firstKey  = "fake-first-provider-key"
		secondKey = "fake-second-provider-key"
	)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := "gpt-image-custom-first"
		if r.Header.Get("Authorization") == "Bearer "+secondKey {
			id = "gpt-image-custom-second"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": id}}})
	}))
	defer provider.Close()
	mode, firstModel, secondModel := modelModeListed, "gpt-image-custom-first", "gpt-image-custom-second"
	first := store.saveProfile(context.Background(), profileInput{
		Name: "中转甲", APIURL: provider.URL, APIKey: firstKey, ModelMode: &mode, Model: &firstModel,
	})
	second := store.saveProfile(context.Background(), profileInput{
		Name: "中转乙", APIURL: provider.URL, APIKey: secondKey, ModelMode: &mode, Model: &secondModel,
	})
	if !first.Saved || !second.Saved {
		t.Fatal("无法保存各自的模型", first.Message, second.Message)
	}
	state, err := store.listProfiles()
	if err != nil || len(state.Profiles) != 2 || state.Profiles[0].Model != firstModel ||
		state.Profiles[1].Model != secondModel || state.Profiles[1].ModelMode != modelModeListed {
		t.Fatal("列表未返回各套中转的模型", state, err)
	}
	for _, item := range []struct{ id, key, model string }{
		{first.ProfileID, firstKey, firstModel},
		{second.ProfileID, secondKey, secondModel},
	} {
		if err := store.activateProfile(item.id); err != nil {
			t.Fatal("无法切换中转", err)
		}
		current, err := store.Resolve(true)
		if err != nil || current.APIKey != item.key || current.Model != item.model || current.ModelMode != modelModeListed {
			t.Fatal("切换未同步模型和密钥", err)
		}
		status := store.Status()
		if status["model"] != item.model || status["model_mode"] != modelModeListed {
			t.Fatal("状态未显示当前模型")
		}
	}
	auto := modelModeAuto
	reset := store.saveProfile(context.Background(), profileInput{
		ID: second.ProfileID, Name: "中转乙", APIURL: provider.URL, ModelMode: &auto,
	})
	current, err := store.Resolve(true)
	if !reset.Saved || err != nil || current.ModelMode != modelModeAuto || current.Model != "" || current.APIKey != secondKey {
		t.Fatal("改回自动选择时未保留原凭据", reset.Message, err)
	}
}

func TestOldProfileFormsPreserveModelsForSameCredentials(t *testing.T) {
	for _, entry := range []string{"侧栏", "网页"} {
		t.Run(entry, func(t *testing.T) {
			store := testStore(t)
			var listed atomic.Bool
			listed.Store(true)
			newProvider := func() *httptest.Server {
				return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					id := "gpt-image-first"
					if !listed.Load() {
						id = "gpt-image-second"
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": id}}})
				}))
			}
			provider := newProvider()
			defer provider.Close()
			replacement := newProvider()
			defer replacement.Close()
			const key = "fake-profile-original-key"
			mode, model := modelModeListed, "gpt-image-first"
			profile := store.saveProfile(context.Background(), profileInput{
				Name: "原有中转", APIURL: provider.URL, APIKey: key, ModelMode: &mode, Model: &model,
			})
			if !profile.Saved {
				t.Fatal(profile.Message)
			}
			save := func(base, key string) {
				t.Helper()
				if entry == "侧栏" {
					result := store.saveProfile(context.Background(), profileInput{
						ID: profile.ProfileID, Name: "改名后的中转", APIURL: base, APIKey: key,
					})
					if !result.Saved {
						t.Fatal(result.Message)
					}
					return
				}
				current, err := store.Resolve(false)
				if err != nil {
					t.Fatal(err)
				}
				ui := &configurationServer{store: store, host: "127.0.0.1:45678", token: randomID()}
				body, _ := json.Marshal(map[string]string{
					"api_url": base, "api_key": key, "profile_id": current.ProfileID, "profile_revision": current.ProfileRevision,
				})
				response := apiRequest(ui, "POST", "/api/save", string(body), ui.token, "http://"+ui.host)
				var result connectionResult
				if json.Unmarshal(response.Body.Bytes(), &result) != nil || !result.Saved {
					t.Fatal("备用网页未保存", response.Code, result.Message)
				}
			}
			assertMode := func(wantMode, wantModel string) {
				t.Helper()
				current, err := store.Resolve(false)
				if err != nil || current.ModelMode != wantMode || current.Model != wantModel {
					t.Fatal("沿用或重置模型失败", current.ModelMode, current.Model, err)
				}
			}
			listed.Store(false)
			save(provider.URL, "")
			assertMode(modelModeListed, model)
			save(provider.URL+"/v1/", key)
			assertMode(modelModeListed, model)
			save(provider.URL, "fake-profile-replacement-key")
			assertMode(modelModeAuto, "")

			mode, model = modelModeListed, "gpt-image-second"
			selected := store.saveProfile(context.Background(), profileInput{
				ID: profile.ProfileID, Name: "重新选模", APIURL: provider.URL, ModelMode: &mode, Model: &model,
			})
			if !selected.Saved {
				t.Fatal(selected.Message)
			}
			save(replacement.URL, "fake-profile-replacement-key")
			assertMode(modelModeAuto, "")
		})
	}
}
