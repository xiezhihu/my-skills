package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

var errNotConfigured = errors.New("尚未配置图片服务。请打开右侧「生图中转」，或运行 configure 打开备用配置页")

type storedSecret struct {
	Kind string `json:"kind"`
	Data string `json:"data"`
}

type keyVault interface {
	Seal(string) (storedSecret, error)
	Open(storedSecret) (string, error)
	Delete(storedSecret)
}

type diskConfig struct {
	Version int          `json:"version"`
	APIURL  string       `json:"api_url"`
	Secret  storedSecret `json:"secret"`
}

type settings struct {
	APIURL          string
	APIKey          string
	ModelMode       string
	Model           string
	Source          string
	Storage         string
	ProfileID       string
	ProfileName     string
	ProfileRevision string
}

type configStore struct {
	path  string
	vault keyVault
}

func defaultConfigStore() (*configStore, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return nil, errors.New("无法找到用户配置目录，请检查系统的用户目录设置")
	}
	return &configStore{path: filepath.Join(dir, "codex-image2", "profiles.json"), vault: platformVault{}}, nil
}

func randomID() string {
	var data [24]byte
	if _, err := rand.Read(data[:]); err != nil {
		panic("system random source unavailable")
	}
	return hex.EncodeToString(data[:])
}

// 已保存的地址和密钥成对使用。本地配置损坏时不回退到其他中转。
func (s *configStore) Resolve(requireKey bool) (settings, error) {
	disk, exists, err := s.readProfiles()
	if err != nil {
		return settings{Source: "local"}, err
	}
	if exists {
		index := disk.index(disk.Active)
		if index < 0 {
			if requireKey {
				return settings{Source: "none"}, errNotConfigured
			}
			return settings{Source: "none"}, nil
		}
		current := disk.Profiles[index]
		value := settings{
			APIURL: current.APIURL, Source: "local", Storage: current.Secret.Kind,
			ModelMode: current.ModelMode, Model: current.Model,
			ProfileID: current.ID, ProfileName: current.Name, ProfileRevision: current.Revision,
		}
		if requireKey {
			value.APIKey, err = s.openProfileKey(current)
			if err != nil {
				return value, err
			}
		}
		return value, nil
	}
	return resolveEnvironment(requireKey)
}

func resolveEnvironment(requireKey bool) (settings, error) {
	key := strings.TrimSpace(os.Getenv("CODEX_API_KEY"))
	base := strings.TrimSpace(os.Getenv("CODEX_API_URL"))
	if base == "" {
		base = defaultAPIURL
	}
	base, err := normalizeAPIBase(base)
	if err != nil {
		return settings{Source: "environment"}, err
	}
	value := settings{APIURL: base, APIKey: key, ModelMode: modelModeAuto, Source: "environment", Storage: "environment"}
	if key == "" {
		value.Source = "none"
		value.Storage = ""
		if requireKey {
			return value, errNotConfigured
		}
	} else if err := validateKey(key); err != nil {
		return value, err
	}
	return value, nil
}

func resolveSettings(requireKey bool) (settings, error) {
	store, err := defaultConfigStore()
	if err != nil {
		return settings{}, err
	}
	return store.Resolve(requireKey)
}

func normalizeAPIBase(input string) (string, error) {
	input = strings.TrimSpace(input)
	if input == "" {
		return "", errors.New("请填写 API 地址")
	}
	if len(input) > 2048 {
		return "", errors.New("API 地址过长，请检查填写的网址")
	}
	if !strings.Contains(input, "://") {
		input = "https://" + input
	}
	u, err := url.Parse(input)
	if err != nil || u.Hostname() == "" || strings.ContainsAny(u.Host, " \t\r\n\\") {
		return "", errors.New("API 地址格式不正确，请填写服务商提供的网址")
	}
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		return "", errors.New("API 地址不能包含账号、密码、查询参数或 # 片段")
	}
	loopback := strings.EqualFold(u.Hostname(), "localhost")
	if ip := net.ParseIP(u.Hostname()); ip != nil {
		loopback = ip.IsLoopback()
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && loopback) {
		return "", errors.New("API 地址需要使用 https://；本机调试地址可使用 http://")
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	u.Path = strings.TrimRight(u.Path, "/")
	for _, suffix := range []string{"/images/generations", "/images/edits", "/models"} {
		if strings.HasSuffix(u.Path, suffix) {
			u.Path = strings.TrimSuffix(u.Path, suffix)
			break
		}
	}
	if !strings.HasSuffix(u.Path, "/v1") {
		u.Path += "/v1"
	}
	u.RawPath = ""
	base := u.String()
	if len(base) > 2048 {
		return "", errors.New("API 地址过长，请检查填写的网址")
	}
	return base, nil
}

func validateKey(key string) error {
	if key == "" {
		return errors.New("请填写 API 密钥")
	}
	if len(key) > 1024 {
		return errors.New("密钥过长，请确认粘贴的是 API Key")
	}
	for _, c := range key {
		if c <= 32 || c > 126 {
			return errors.New("密钥中含有空格、换行或非英文字符，请检查复制的内容")
		}
	}
	return nil
}

func (s *configStore) writeProfiles(disk profilesConfig) error {
	data, err := json.MarshalIndent(disk, "", "  ")
	if err != nil || len(data)+1 > maxProfilesFile {
		return errors.New("配置过大，请移除不再使用的中转")
	}
	file, err := os.CreateTemp(filepath.Dir(s.path), ".profiles-*")
	if err != nil {
		return errors.New("无法创建配置文件，请检查目录权限")
	}
	temp := file.Name()
	defer os.Remove(temp)
	err = file.Chmod(0600)
	if err == nil {
		_, err = file.Write(append(data, '\n'))
	}
	if err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil || closeErr != nil {
		return errors.New("无法写入配置文件，请检查磁盘空间和目录权限")
	}
	if err := replaceConfig(temp, s.path); err != nil {
		return errors.New("无法保存配置文件，请检查目录权限")
	}
	return nil
}

func (s *configStore) Status() map[string]any {
	value, err := s.Resolve(true)
	result := map[string]any{"configured": err == nil, "source": value.Source, "api_url": value.APIURL, "storage": value.Storage, "config_path": s.path}
	result["active_profile"] = value.ProfileID
	result["profile_name"] = value.ProfileName
	result["profile_revision"] = value.ProfileRevision
	if value.ModelMode == "" {
		value.ModelMode = modelModeAuto
	}
	result["model_mode"] = value.ModelMode
	result["model"] = value.Model
	if err != nil {
		result["message"] = err.Error()
	}
	return result
}

func runStatus(argv []string) error {
	if len(argv) != 0 {
		return fmt.Errorf("status 不需要参数")
	}
	store, err := defaultConfigStore()
	if err != nil {
		return err
	}
	printJSON(store.Status())
	return nil
}
