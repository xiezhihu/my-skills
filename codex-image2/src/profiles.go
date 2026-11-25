package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	legacyProfileID = "original"
	maxProfiles     = 48
	maxProfilesFile = 512 * 1024
	maxProfileInput = 8192
	modelModeAuto   = "auto"
	modelModeListed = "listed"
	modelModeManual = "manual"
)

var (
	errActiveChanged  = errors.New("当前中转已在其他窗口切换，请刷新页面后再试")
	errProfileChanged = errors.New("这套中转已在其他窗口修改，请刷新后再试")
	errProfileMissing = errors.New("找不到这套中转，请刷新列表后再试")
	errConfigBusy     = errors.New("另一个窗口正在保存图片服务配置，请稍后重试")
)

type profileRecord struct {
	ID        string       `json:"id"`
	Name      string       `json:"name"`
	APIURL    string       `json:"api_url"`
	Secret    storedSecret `json:"secret"`
	Revision  string       `json:"revision"`
	ModelMode string       `json:"model_mode,omitempty"`
	Model     string       `json:"model,omitempty"`
}

type profilesConfig struct {
	Version  int             `json:"version"`
	Active   string          `json:"active_id"`
	Profiles []profileRecord `json:"profiles"`
}

func (d profilesConfig) index(id string) int {
	for i, profile := range d.Profiles {
		if profile.ID == id {
			return i
		}
	}
	return -1
}

func readConfigFile(path string, dest any) (bool, error) {
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return true, errors.New("无法读取本地图片服务配置，请检查目录权限")
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxProfilesFile+1))
	if err != nil {
		return true, errors.New("无法读取本地图片服务配置，请检查目录权限")
	}
	if len(data) > maxProfilesFile || json.Unmarshal(data, dest) != nil {
		return true, errors.New("本地图片服务配置损坏，请先修复配置文件")
	}
	return true, nil
}

func (s *configStore) readLegacy() (diskConfig, bool, error) {
	var legacy diskConfig
	exists, err := readConfigFile(filepath.Join(filepath.Dir(s.path), "config.json"), &legacy)
	if !exists || err != nil {
		return legacy, exists, err
	}
	if legacy.Version != 1 || legacy.Secret.Kind == "" || legacy.Secret.Data == "" {
		return legacy, true, errors.New("旧图片服务配置格式无效，请先修复配置文件")
	}
	return legacy, true, nil
}

func (s *configStore) readProfiles() (profilesConfig, bool, error) {
	disk := profilesConfig{Version: 1, Profiles: []profileRecord{}}
	var saved profilesConfig
	exists, err := readConfigFile(s.path, &saved)
	if err != nil {
		return disk, true, err
	}
	if !exists {
		legacy, legacyExists, err := s.readLegacy()
		if !legacyExists || err != nil {
			return disk, legacyExists, err
		}
		// 保留原密文或钥匙串引用。只有首次成功写入时才创建新配置。
		saved = profilesConfig{Version: 1, Active: legacyProfileID, Profiles: []profileRecord{
			{ID: legacyProfileID, Name: "原有中转", APIURL: legacy.APIURL, Secret: legacy.Secret, Revision: legacyProfileID},
		}}
	}
	if saved.Version != 1 || saved.Profiles == nil || len(saved.Profiles) > maxProfiles {
		return disk, true, errors.New("本地中转配置的版本或格式无效，请先修复配置文件")
	}
	seen := make(map[string]bool, len(saved.Profiles))
	for i, profile := range saved.Profiles {
		base, err := normalizeAPIBase(profile.APIURL)
		if profile.ModelMode == "" {
			profile.ModelMode = modelModeAuto
		}
		if err != nil || !validProfileID(profile.ID) || seen[profile.ID] ||
			!validProfileName(profile.Name) || profile.Secret.Kind == "" || profile.Secret.Data == "" ||
			!validProfileID(profile.Revision) || !validProfileModel(profile.ModelMode, profile.Model) {
			return disk, true, errors.New("本地中转配置包含无效的档案，请先修复配置文件")
		}
		seen[profile.ID] = true
		profile.APIURL = base
		saved.Profiles[i] = profile
	}
	if saved.Active != "" && !seen[saved.Active] {
		return disk, true, errors.New("本地配置中找不到当前中转，请先修复配置文件")
	}
	return saved, true, nil
}

func validProfileID(id string) bool {
	if id == legacyProfileID {
		return true
	}
	_, err := hex.DecodeString(id)
	return len(id) == 48 && err == nil
}

func validProfileName(name string) bool {
	count := utf8.RuneCountInString(name)
	return strings.TrimSpace(name) == name && count > 0 && count <= 64 &&
		strings.IndexFunc(name, unicode.IsControl) < 0
}

func validProfileModel(mode, model string) bool {
	switch mode {
	case modelModeAuto:
		return model == ""
	case modelModeListed:
		return isImageModel(model) && validModelID(model)
	case modelModeManual:
		return validModelID(model)
	default:
		return false
	}
}

func (s *configStore) openProfileKey(profile profileRecord) (string, error) {
	key, err := s.vault.Open(profile.Secret)
	if err != nil || validateKey(key) != nil {
		return "", errors.New("无法读取此中转的密钥，请解锁系统凭据存储或重新填写密钥")
	}
	return key, nil
}

// 旧版表单省略模型字段时，只有同一套凭据才能沿用原来的选择。
func (s *configStore) inheritedProfileModel(original profileRecord, base, replacementKey string) (string, string) {
	if original.Model == "" || original.APIURL != base {
		return modelModeAuto, ""
	}
	if replacementKey != "" {
		key, err := s.openProfileKey(original)
		if err != nil || key != replacementKey {
			return modelModeAuto, ""
		}
	}
	return original.ModelMode, original.Model
}

func (s *configStore) withProfileLock(run func() error) error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0700); err != nil {
		return errors.New("无法创建图片服务配置目录，请检查目录权限")
	}
	f, err := os.OpenFile(s.path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return errors.New("无法锁定图片服务配置，请检查目录权限")
	}
	defer f.Close()
	for deadline := time.Now().Add(2 * time.Second); ; {
		locked, err := tryConfigLock(f)
		if err != nil {
			return errors.New("无法锁定图片服务配置，请检查本地文件系统")
		}
		if locked {
			// 关闭文件会释放锁，包括进程异常退出。
			return run()
		}
		if time.Now().After(deadline) {
			return errConfigBusy
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func (s *configStore) dropSecret(disk profilesConfig, secret storedSecret) {
	if secret.Kind == "" {
		return
	}
	for _, profile := range disk.Profiles {
		if secret == profile.Secret {
			return
		}
	}
	// 旧配置仍可供回退，保留它所引用的钥匙串项。
	legacy, exists, err := s.readLegacy()
	if !exists || (err == nil && legacy.Secret != secret) {
		s.vault.Delete(secret)
	}
}

func (s *configStore) putProfile(disk *profilesConfig, index int, record profileRecord, key string, activate bool) error {
	if index < 0 && len(disk.Profiles) >= maxProfiles {
		return errors.New("中转数量已达到上限，请先移除不用的中转")
	}
	var previous storedSecret
	if index >= 0 {
		previous = disk.Profiles[index].Secret
	}
	if key != "" {
		secret, err := s.vault.Seal(key)
		if err != nil {
			return errors.New("无法保存密钥，请检查系统凭据存储权限或解锁登录钥匙串")
		}
		record.Secret = secret
	}
	record.Revision = randomID()
	if index < 0 {
		disk.Profiles = append(disk.Profiles, record)
	} else {
		disk.Profiles[index] = record
	}
	if activate || len(disk.Profiles) == 1 {
		disk.Active = record.ID
	}
	if err := s.writeProfiles(*disk); err != nil {
		if key != "" {
			s.vault.Delete(record.Secret)
		}
		return err
	}
	s.dropSecret(*disk, previous)
	return nil
}

// SaveCurrent 防止备用配置页覆盖已切换或修改的中转。
func (s *configStore) SaveCurrent(base, key string, expected settings, keepKey bool) error {
	base, err := normalizeAPIBase(base)
	if err != nil {
		return err
	}
	key = strings.TrimSpace(key)
	if err := validateKey(key); err != nil {
		return err
	}
	return s.withProfileLock(func() error {
		disk, _, err := s.readProfiles()
		if err != nil {
			return err
		}
		if disk.Active != expected.ProfileID {
			return errActiveChanged
		}
		index := disk.index(disk.Active)
		record := profileRecord{Name: "默认中转"}
		if index < 0 {
			record.ID = randomID()
		} else {
			record = disk.Profiles[index]
			if record.Revision != expected.ProfileRevision {
				return errProfileChanged
			}
			if keepKey {
				if record.APIURL != base {
					return errors.New("更换 API 地址时，请输入该服务对应的密钥")
				}
				key = ""
			}
		}
		record.ModelMode, record.Model = s.inheritedProfileModel(record, base, key)
		record.APIURL = base
		return s.putProfile(&disk, index, record, key, true)
	})
}

func (s *configStore) Save(base, key string) error {
	current, err := s.Resolve(false)
	if err != nil {
		return err
	}
	return s.SaveCurrent(base, key, current, false)
}

type profileInput struct {
	ID                string  `json:"id"`
	Name              string  `json:"name"`
	APIURL            string  `json:"api_url"`
	APIKey            string  `json:"api_key"`
	ModelMode         *string `json:"model_mode"`
	Model             *string `json:"model"`
	Activate          bool    `json:"activate"`
	ConfirmUnverified bool    `json:"confirm_unverified"`
}

type profileSummary struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	APIURL    string `json:"api_url"`
	ModelMode string `json:"model_mode"`
	Model     string `json:"model"`
}

type profileState struct {
	ActiveID string           `json:"active_id"`
	Profiles []profileSummary `json:"profiles"`
	Source   string           `json:"source"`
}

type profileResponse struct {
	connectionResult
	*profileState
	ProfileID string `json:"profile_id,omitempty"`
}

func (s *configStore) listProfiles() (profileState, error) {
	disk, exists, err := s.readProfiles()
	if err != nil {
		return profileState{}, err
	}
	source := "local"
	if !exists {
		source = "none"
		if strings.TrimSpace(os.Getenv("CODEX_API_KEY")) != "" {
			source = "environment"
		}
	}
	result := profileState{ActiveID: disk.Active, Profiles: make([]profileSummary, 0, len(disk.Profiles)), Source: source}
	for _, profile := range disk.Profiles {
		result.Profiles = append(result.Profiles, profileSummary{
			ID: profile.ID, Name: profile.Name, APIURL: profile.APIURL, ModelMode: profile.ModelMode, Model: profile.Model,
		})
	}
	return result, nil
}

func (s *configStore) candidateProfile(input profileInput) (profileRecord, string, profileRecord, error) {
	disk, _, err := s.readProfiles()
	if err != nil {
		return profileRecord{}, "", profileRecord{}, err
	}
	original := profileRecord{}
	if input.ID != "" {
		i := disk.index(input.ID)
		if i < 0 {
			return profileRecord{}, "", original, errProfileMissing
		}
		original = disk.Profiles[i]
	}
	base, err := normalizeAPIBase(input.APIURL)
	if err != nil {
		return profileRecord{}, "", original, err
	}
	record := profileRecord{ID: input.ID, Name: strings.TrimSpace(input.Name), APIURL: base, Secret: original.Secret}
	key := strings.TrimSpace(input.APIKey)
	if key == "" && original.ID != "" {
		if base != original.APIURL {
			return record, "", original, errors.New("更换 API 地址时，请输入该服务对应的密钥")
		}
		key, err = s.openProfileKey(original)
	}
	if err == nil {
		err = validateKey(key)
	}
	return record, key, original, err
}

func (s *configStore) testProfile(ctx context.Context, input profileInput) connectionResult {
	record, key, _, err := s.candidateProfile(input)
	if err != nil {
		return connectionResult{Level: "error", Message: err.Error(), Models: []string{}, ModelsStatus: "error"}
	}
	return checkProfileConnection(ctx, record.APIURL, key)
}

func checkProfileConnection(ctx context.Context, base, key string) connectionResult {
	result := checkConnectionWithin(ctx, base, key, 12*time.Second)
	result.Models = slices.DeleteFunc(result.Models, func(id string) bool { return !isImageModel(id) })
	if result.Models == nil {
		result.Models = []string{}
	}
	switch {
	case result.Level == "error":
		result.ModelsStatus = "error"
	case !result.ModelsChecked:
		result.ModelsStatus = "unsupported"
	case len(result.Models) == 0:
		result.ModelsStatus = "empty"
	default:
		result.ModelsStatus = "available"
	}
	return result
}

func (s *configStore) saveProfile(ctx context.Context, input profileInput) profileResponse {
	failed := func(err error) profileResponse {
		return profileResponse{connectionResult: connectionResult{Level: "error", Message: err.Error()}}
	}
	if !validProfileName(strings.TrimSpace(input.Name)) {
		return failed(errors.New("请填写 1 到 64 个字符的中转名称"))
	}
	record, key, original, err := s.candidateProfile(input)
	if err != nil {
		return failed(err)
	}
	replacementKey := strings.TrimSpace(input.APIKey)
	modelSpecified := input.ModelMode != nil || input.Model != nil
	if modelSpecified {
		if input.ModelMode != nil {
			record.ModelMode = *input.ModelMode
		}
		if input.Model != nil {
			record.Model = strings.TrimSpace(*input.Model)
		}
		if !validProfileModel(record.ModelMode, record.Model) || strings.Contains(record.Model, key) {
			return failed(errors.New("请选择有效的生图模型，或检查手填模型 ID"))
		}
	} else {
		record.ModelMode, record.Model = s.inheritedProfileModel(original, record.APIURL, replacementKey)
	}
	result := checkProfileConnection(ctx, record.APIURL, key)
	if result.Level == "error" {
		result.Message += "。配置未保存"
		return profileResponse{connectionResult: result}
	}
	if modelSpecified {
		switch record.ModelMode {
		case modelModeListed:
			if !slices.Contains(result.Models, record.Model) {
				result.OK = false
				result.Level = "error"
				result.Message = "所选生图模型未出现在当前中转的模型列表中，请重新拉取后改选。配置未保存"
				return profileResponse{connectionResult: result}
			}
		case modelModeManual:
			result.OK = false
			result.Level = "warning"
			result.Message = "手填模型的生图权限未经验证，请确认后保存"
		}
	}
	if !result.OK && !input.ConfirmUnverified {
		result.RequiresConfirmation = true
		return profileResponse{connectionResult: result}
	}
	err = s.withProfileLock(func() error {
		disk, _, err := s.readProfiles()
		if err != nil {
			return err
		}
		i := disk.index(record.ID)
		if record.ID == "" {
			record.ID = randomID()
		} else if i < 0 || disk.Profiles[i] != original {
			return errProfileChanged
		}
		return s.putProfile(&disk, i, record, replacementKey, input.Activate)
	})
	if err != nil {
		return failed(err)
	}
	result.Saved = true
	switch {
	case record.ModelMode == modelModeManual:
		result.Message = "中转已保存，手填模型尚未验证"
	case record.ModelMode == modelModeListed:
		result.Message = "中转已保存，保留当前选择的生图模型"
	case result.OK:
		result.Message = "中转已保存，检测到生图模型 " + result.Model
	default:
		result.Message = "中转已保存，尚未验证生图权限"
	}
	state, err := s.listProfiles()
	response := profileResponse{connectionResult: result, ProfileID: record.ID}
	if err == nil {
		response.profileState = &state
	}
	return response
}

func (s *configStore) activateProfile(id string) error {
	disk, _, err := s.readProfiles()
	if err != nil {
		return err
	}
	index := disk.index(id)
	if index < 0 {
		return errProfileMissing
	}
	target := disk.Profiles[index]
	if _, err := s.openProfileKey(target); err != nil {
		return err
	}
	return s.withProfileLock(func() error {
		disk, _, err := s.readProfiles()
		if err != nil {
			return err
		}
		index := disk.index(id)
		if index < 0 || disk.Profiles[index] != target {
			return errProfileChanged
		}
		disk.Active = id
		return s.writeProfiles(disk)
	})
}

func (s *configStore) removeProfile(id string) error {
	return s.withProfileLock(func() error {
		disk, _, err := s.readProfiles()
		if err != nil {
			return err
		}
		i := disk.index(id)
		if i < 0 {
			return errProfileMissing
		}
		secret := disk.Profiles[i].Secret
		disk.Profiles = append(disk.Profiles[:i], disk.Profiles[i+1:]...)
		if disk.Active == id {
			disk.Active = ""
		}
		if err := s.writeProfiles(disk); err != nil {
			return err
		}
		s.dropSecret(disk, secret)
		return nil
	})
}

func readProfileInput(r io.Reader) (profileInput, error) {
	var input profileInput
	data, err := io.ReadAll(io.LimitReader(r, maxProfileInput+1))
	if err == nil && len(data) <= maxProfileInput && bytes.HasPrefix(bytes.TrimSpace(data), []byte("{")) {
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&input) == nil && decoder.Decode(new(any)) == io.EOF {
			return input, nil
		}
	}
	return profileInput{}, errors.New("请通过标准输入提供一条 JSON 配置，内容格式不正确或过长")
}

func runProfiles(argv []string) error {
	if len(argv) != 1 {
		return errors.New("用法：profiles <list|test|save|activate|remove>，密钥只能通过标准输入提交")
	}
	store, err := defaultConfigStore()
	if err != nil {
		return err
	}
	switch argv[0] {
	case "list":
	case "test", "save", "activate", "remove":
		input, err := readProfileInput(os.Stdin)
		if err != nil {
			return err
		}
		switch argv[0] {
		case "test":
			printJSON(store.testProfile(context.Background(), input))
			return nil
		case "save":
			printJSON(store.saveProfile(context.Background(), input))
			return nil
		case "activate":
			err = store.activateProfile(input.ID)
		case "remove":
			err = store.removeProfile(input.ID)
		}
		if err != nil {
			printJSON(connectionResult{Level: "error", Message: err.Error()})
			return nil
		}
	default:
		return errors.New("不支持此中转操作")
	}
	state, err := store.listProfiles()
	if err != nil {
		printJSON(connectionResult{Level: "error", Message: err.Error()})
		return nil
	}
	printJSON(state)
	return nil
}
