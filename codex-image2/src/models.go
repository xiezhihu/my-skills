package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// 同一批次共享模型列表查询结果，包括失败结果；查询不写入本地配置。
type imageModelSelector struct {
	mu    sync.Mutex
	cache map[[32]byte]modelListing
}

type modelListing struct {
	ids       []string
	available bool
}

var errInvalidModelList = errors.New("模型列表格式不兼容")

type imageModelChoice struct {
	id   string
	mode string
}

func (m imageModelChoice) dryRunSelection() string {
	if m.mode == modelModeAuto {
		return modelModeAuto
	}
	return m.id
}

func (m imageModelChoice) requestError(err error) error {
	switch m.mode {
	case modelModeManual:
		return fmt.Errorf("手填模型的图片请求失败，请确认模型 ID 和权限，或在「生图中转」改选模型。%w", err)
	case modelModeListed:
		return fmt.Errorf("所选模型的图片请求失败，请检查生图权限，或在「生图中转」改选模型。%w", err)
	default:
		return err
	}
}

func hasExplicitModelError(status int, body []byte) bool {
	if status != http.StatusBadRequest && status != http.StatusUnprocessableEntity {
		return false
	}
	var response struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &response) != nil {
		return false
	}
	switch response.Error.Code {
	case "invalid_model", "model_access_denied", "model_not_available", "model_not_found", "model_not_supported", "unsupported_model":
		return true
	default:
		return false
	}
}

func listedImageModel(ids []string) string {
	if slices.Contains(ids, preferredModel) {
		return preferredModel
	}
	if slices.Contains(ids, defaultModel) {
		return defaultModel
	}
	model := ""
	for _, id := range ids {
		if isImageModel(id) && (model == "" || id < model) {
			model = id
		}
	}
	if model == "" {
		return defaultModel
	}
	return model
}

func isImageModel(id string) bool {
	return id == "gpt-image" || strings.HasPrefix(id, "gpt-image-")
}

func hasImageModel(ids []string) bool {
	for _, id := range ids {
		if isImageModel(id) {
			return true
		}
	}
	return false
}

func validModelID(id string) bool {
	return id != "" && id != modelModeAuto && len(id) <= 256 && utf8.ValidString(id) &&
		strings.IndexFunc(id, func(r rune) bool { return !unicode.IsGraphic(r) || unicode.IsSpace(r) }) < 0
}

// 模型名由服务商返回，只保留可显示的 ID，防止响应借模型名回显密钥。
func displayModelIDs(ids []string, key string) []string {
	seen := make(map[string]bool)
	result := make([]string, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if !validModelID(id) || (key != "" && strings.Contains(id, key)) || seen[id] {
			continue
		}
		seen[id] = true
		result = append(result, id)
	}
	priority := func(id string) int {
		if id == preferredModel {
			return 0
		}
		if id == defaultModel {
			return 1
		}
		if isImageModel(id) {
			return 2
		}
		return 3
	}
	sort.Slice(result, func(i, j int) bool {
		a, b := priority(result[i]), priority(result[j])
		if a != b {
			return a < b
		}
		return result[i] < result[j]
	})
	return result
}

func fetchModelList(ctx context.Context, base, key string, timeout time.Duration) ([]string, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/models", nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := diagnosticClient(timeout).Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, resp.StatusCode, nil
	}
	const maxModelListBytes = 2 * 1024 * 1024
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxModelListBytes+1))
	if err != nil {
		return nil, 0, err
	}
	var models struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if len(body) > maxModelListBytes || json.Unmarshal(body, &models) != nil || models.Data == nil {
		return nil, resp.StatusCode, errInvalidModelList
	}
	ids := make([]string, 0, len(models.Data))
	for _, model := range models.Data {
		ids = append(ids, model.ID)
	}
	return ids, resp.StatusCode, nil
}

func (s *imageModelSelector) listing(ctx context.Context, config settings, timeout time.Duration) modelListing {
	s.mu.Lock()
	defer s.mu.Unlock()
	cacheKey := sha256.Sum256([]byte(config.APIURL + "\x00" + config.APIKey))
	if result, ok := s.cache[cacheKey]; ok {
		return result
	}
	if timeout <= 0 || timeout > 8*time.Second {
		timeout = 8 * time.Second
	}
	ids, status, err := fetchModelList(ctx, config.APIURL, config.APIKey, timeout)
	result := modelListing{}
	if err == nil && status >= 200 && status < 300 {
		result = modelListing{ids: displayModelIDs(ids, config.APIKey), available: true}
	}
	if s.cache == nil {
		s.cache = make(map[[32]byte]modelListing)
	}
	s.cache[cacheKey] = result
	return result
}

func (s *imageModelSelector) Select(ctx context.Context, config settings, requested string, dryRun bool, timeout time.Duration) string {
	if requested != "" && requested != modelModeAuto {
		return requested
	}
	if dryRun {
		return defaultModel
	}
	// 自动模式保留对隐藏模型列表的中转的回退行为。
	return listedImageModel(s.listing(ctx, config, timeout).ids)
}

func selectedImageModel(config settings, args commonArgs) (imageModelChoice, error) {
	if args.model != "" && args.model != modelModeAuto {
		if !validModelID(args.model) {
			return imageModelChoice{}, errors.New("指定的模型 ID 格式不正确")
		}
		return imageModelChoice{id: args.model}, nil
	}
	selector := args.modelSelector
	if selector == nil {
		selector = &imageModelSelector{}
	}
	ctx := context.Background()
	if args.model == "" {
		switch config.ModelMode {
		case modelModeListed:
			if !args.dryRun {
				list := selector.listing(ctx, config, args.timeout)
				if !list.available {
					return imageModelChoice{}, errors.New("无法复查当前中转的模型列表，请在「生图中转」重新拉取或改选模型")
				}
				if !slices.Contains(list.ids, config.Model) {
					return imageModelChoice{}, errors.New("所选生图模型已不在当前中转的列表中，请在「生图中转」重新拉取或改选模型")
				}
			}
			return imageModelChoice{id: config.Model, mode: modelModeListed}, nil
		case modelModeManual:
			return imageModelChoice{id: config.Model, mode: modelModeManual}, nil
		}
	}
	return imageModelChoice{id: selector.Select(ctx, config, modelModeAuto, args.dryRun, args.timeout), mode: modelModeAuto}, nil
}
