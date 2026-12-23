package service

import (
	"context"
	"crypto/cipher"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/basketikun/chatgpt2api/internal/repository"
	"github.com/google/uuid"
)

var ErrUnauthorized = errors.New("密钥无效或已失效，请重新登录")
var ErrKeyNotRecoverable = errors.New("此密钥只保存了哈希，请编辑并填入原密钥或新的密钥")

type KeyFieldError struct {
	Field   string
	message string
}

func (e *KeyFieldError) Error() string { return e.message }

const maxPlanColumnLength = 1024

var planIdentifierPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

var defaultPlanOptions = []string{
	"free",
	"plus",
	"team",
	"pro",
	"self_serve_business_prolite",
}

// NormalizePlans 规范化并校验密钥订阅等级列表（去空格、转小写、去重保序），
// 支持通配符 "*"；其他每项须符合合法套餐标识格式，拒绝空串、含逗号、非法字符或超长标识。
func NormalizePlans(plans []string) ([]string, error) {
	if len(plans) == 0 {
		return nil, errors.New("请至少选择一个订阅等级")
	}
	result := make([]string, 0, len(plans))
	seen := make(map[string]bool, len(plans))
	for _, raw := range plans {
		value := strings.ToLower(strings.TrimSpace(raw))
		if value == "*" {
			return []string{"*"}, nil
		}
		if !planIdentifierPattern.MatchString(value) {
			return nil, fmt.Errorf("订阅等级格式不正确: %q", raw)
		}
		if seen[value] {
			continue
		}
		seen[value] = true
		result = append(result, value)
	}
	if len(result) == 0 {
		return nil, errors.New("请至少选择一个订阅等级")
	}
	if len(strings.Join(result, ",")) > maxPlanColumnLength {
		return nil, errors.New("订阅等级配置过长")
	}
	return result, nil
}

// NormalizeRoutes 规范化并校验线路列表（仅支持 web / codex，去重保序）。
func NormalizeRoutes(routes []string) ([]string, error) {
	if len(routes) == 0 {
		return nil, errors.New("请至少选择一条线路")
	}
	result := make([]string, 0, len(routes))
	seen := make(map[string]bool, len(routes))
	for _, raw := range routes {
		value := strings.ToLower(strings.TrimSpace(raw))
		if value != "web" && value != "codex" {
			return nil, fmt.Errorf("不支持的线路: %q", raw)
		}
		if seen[value] {
			continue
		}
		seen[value] = true
		result = append(result, value)
	}
	return result, nil
}

// SplitPlans 将数据库中逗号分隔的订阅等级字符串解析为去重保序的规范切片。
func SplitPlans(raw string) []string {
	parts := strings.Split(raw, ",")
	result := make([]string, 0, len(parts))
	seen := make(map[string]bool, len(parts))
	for _, part := range parts {
		value := strings.ToLower(strings.TrimSpace(part))
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		result = append(result, value)
	}
	return result
}

// SplitRoutes 将数据库中逗号分隔的线路字符串解析为去重保序的规范切片。
func SplitRoutes(raw string) []string {
	parts := strings.Split(raw, ",")
	result := make([]string, 0, len(parts))
	seen := make(map[string]bool, len(parts))
	for _, part := range parts {
		value := strings.ToLower(strings.TrimSpace(part))
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		result = append(result, value)
	}
	return result
}

type Identity struct {
	ID            string
	Name          string
	Role          string
	Plans         []string
	Routes        []string
	AllowedModels []string
	RateLimitRPM  int
}

type AuthService struct {
	repo      *repository.Repository
	adminKey  string
	vault     cipher.AEAD
	mu        sync.RWMutex
	keys      map[string]cachedKey
	windows   map[string][]time.Time
	lastSweep time.Time
}

type cachedKey struct {
	item      repository.APIKey
	expiresAt time.Time
}

func NewAuthService(repo *repository.Repository, adminKey, dataDir string) (*AuthService, error) {
	vault, err := openAccessKeyVault(dataDir)
	if err != nil {
		return nil, err
	}
	return &AuthService{repo: repo, adminKey: adminKey, vault: vault, keys: map[string]cachedKey{}, windows: map[string][]time.Time{}}, nil
}

func (s *AuthService) apiKey(ctx context.Context, key string) (repository.APIKey, error) {
	s.mu.RLock()
	cached, ok := s.keys[key]
	s.mu.RUnlock()
	if ok && time.Now().Before(cached.expiresAt) {
		return cached.item, nil
	}
	item, err := s.repo.APIKeyByValue(ctx, key)
	if err != nil {
		return item, err
	}
	s.mu.Lock()
	s.keys[key] = cachedKey{item: item, expiresAt: time.Now().Add(30 * time.Second)}
	s.mu.Unlock()
	return item, nil
}

func (s *AuthService) clearKeys() {
	s.mu.Lock()
	clear(s.keys)
	s.mu.Unlock()
}

func (s *AuthService) Authenticate(ctx context.Context, authorization string, touch bool) (Identity, error) {
	scheme, key, ok := strings.Cut(authorization, " ")
	if !ok || !strings.EqualFold(scheme, "bearer") || key == "" {
		return Identity{}, ErrUnauthorized
	}
	if subtle.ConstantTimeCompare([]byte(key), []byte(s.adminKey)) == 1 {
		return Identity{ID: "admin", Name: "管理员", Role: "admin", Routes: []string{"web"}}, nil
	}
	item, err := s.apiKey(ctx, key)
	if errors.Is(err, repository.ErrNotFound) {
		return Identity{}, ErrUnauthorized
	}
	if err != nil {
		return Identity{}, err
	}
	if item.ExpiresAt != nil && !time.Now().Before(*item.ExpiresAt) {
		return Identity{}, ErrUnauthorized
	}
	if touch {
		if err := s.repo.TouchAPIKey(ctx, item.ID, time.Now().UTC()); err != nil {
			return Identity{}, err
		}
	}
	var patterns []string
	if item.AllowedModels != "" {
		patterns = strings.Split(item.AllowedModels, ",")
	}
	var plans []string
	if item.Plan != "*" && item.Plan != "" {
		plans = SplitPlans(item.Plan)
	}
	return Identity{ID: item.ID, Name: item.Name, Role: item.Role, Plans: plans, Routes: SplitRoutes(item.Route), AllowedModels: patterns, RateLimitRPM: item.RateLimitRPM}, nil
}

func (i Identity) AllowsModel(model string) bool {
	if i.Role == "admin" || len(i.AllowedModels) == 0 {
		return true
	}
	model = strings.ToLower(strings.TrimSpace(model))
	names := []string{model}
	for _, effort := range []string{"-standard", "-extended", "-max"} {
		if strings.HasSuffix(model, effort) {
			names = append(names, strings.TrimSuffix(model, effort))
		}
	}
	for _, pattern := range i.AllowedModels {
		for _, name := range names {
			if ok, _ := path.Match(strings.ToLower(pattern), name); ok {
				return true
			}
		}
	}
	return false
}

func (s *AuthService) RetryAfter(identity Identity, now time.Time) int {
	if identity.Role == "admin" || identity.RateLimitRPM <= 0 {
		return 0
	}
	cutoff := now.Add(-time.Minute)
	s.mu.Lock()
	defer s.mu.Unlock()
	if now.Sub(s.lastSweep) >= time.Minute {
		for id, window := range s.windows {
			if len(window) == 0 || !window[len(window)-1].After(cutoff) {
				delete(s.windows, id)
			}
		}
		s.lastSweep = now
	}
	window := s.windows[identity.ID]
	for len(window) > 0 && !window[0].After(cutoff) {
		window = window[1:]
	}
	if len(window) >= identity.RateLimitRPM {
		s.windows[identity.ID] = window
		return max(1, int((window[0].Sub(cutoff)+time.Second-1)/time.Second))
	}
	s.windows[identity.ID] = append(window, now)
	return 0
}

func (s *AuthService) List(ctx context.Context) ([]repository.APIKey, error) {
	return s.repo.APIKeys(ctx, "user")
}

// AvailablePlans 返回密钥管理页可选订阅等级列表：
// 内置基础顺序（free / plus / team / pro / self_serve_business_prolite）
// + 号池中实际存在的 accounts.type + 已有密钥保存过的 plan，去重保序。
func (s *AuthService) AvailablePlans(ctx context.Context, keys []repository.APIKey) ([]string, error) {
	accountTypes, err := s.repo.AccountTypes(ctx)
	if err != nil {
		return nil, err
	}
	result := make([]string, 0, len(defaultPlanOptions)+len(accountTypes))
	seen := make(map[string]bool, len(defaultPlanOptions)+len(accountTypes))
	add := func(raw string) {
		value := strings.ToLower(strings.TrimSpace(raw))
		if !planIdentifierPattern.MatchString(value) || seen[value] {
			return
		}
		seen[value] = true
		result = append(result, value)
	}
	for _, plan := range defaultPlanOptions {
		add(plan)
	}
	for _, accountType := range accountTypes {
		add(accountType)
	}
	for _, item := range keys {
		for _, plan := range SplitPlans(item.Plan) {
			add(plan)
		}
	}
	return result, nil
}

func (s *AuthService) Reveal(ctx context.Context, id string) (string, error) {
	item, err := s.repo.APIKeyByID(ctx, id)
	if err != nil {
		return "", err
	}
	if item.Role != "user" {
		return "", repository.ErrNotFound
	}
	if !item.CanReveal() {
		return "", ErrKeyNotRecoverable
	}
	return s.unprotectKey(item)
}

type KeyPolicy struct {
	AllowedModels []string   `json:"allowed_models"`
	RateLimitRPM  int        `json:"rate_limit_rpm"`
	ExpiresAt     *time.Time `json:"expires_at"`
}

func (p *KeyPolicy) Apply(item *repository.APIKey) error {
	if p == nil {
		return nil
	}
	if p.RateLimitRPM < 0 || p.RateLimitRPM > 100_000 {
		return errors.New("每分钟请求上限须在 0 至 100000 之间")
	}
	models := make([]string, 0, len(p.AllowedModels))
	for _, pattern := range p.AllowedModels {
		pattern = strings.TrimSpace(pattern)
		if pattern == "" {
			continue
		}
		if _, err := path.Match(pattern, ""); err != nil || strings.Contains(pattern, ",") {
			return errors.New("模型白名单包含格式不正确的模式")
		}
		models = append(models, pattern)
	}
	item.AllowedModels, item.RateLimitRPM, item.ExpiresAt = strings.Join(models, ","), p.RateLimitRPM, p.ExpiresAt
	return nil
}

func keyPlans(plan []string) string {
	if slices.Contains(plan, "*") {
		return "*"
	}
	return strings.Join(plan, ",")
}

func (s *AuthService) Create(ctx context.Context, name string, key string, plan []string, route []string, policy *KeyPolicy) (repository.APIKey, string, error) {
	generated := ""
	if strings.TrimSpace(key) == "" {
		var secret [32]byte
		if _, err := rand.Read(secret[:]); err != nil {
			return repository.APIKey{}, "", errors.New("无法生成密钥，请重试")
		}
		key = "sk-" + base64.RawURLEncoding.EncodeToString(secret[:])
		generated = key
	}
	normalizedPlans, err := NormalizePlans(plan)
	if err != nil {
		return repository.APIKey{}, "", err
	}
	normalizedRoutes, err := NormalizeRoutes(route)
	if err != nil {
		return repository.APIKey{}, "", err
	}
	if err := s.validateUserKey(ctx, key, ""); err != nil {
		return repository.APIKey{}, "", err
	}
	name, err = s.availableName(ctx, name, "")
	if err != nil {
		return repository.APIKey{}, "", err
	}
	item := repository.APIKey{ID: strings.ReplaceAll(uuid.NewString(), "-", ""), Name: name, Role: "user", Plan: keyPlans(normalizedPlans), Route: strings.Join(normalizedRoutes, ","), Enabled: true, CreatedAt: time.Now().UTC()}
	if err := policy.Apply(&item); err != nil {
		return repository.APIKey{}, "", err
	}
	s.protectKey(&item, key)
	if err := s.repo.SaveAPIKey(ctx, item); err != nil {
		return repository.APIKey{}, "", err
	}
	return item, generated, nil
}

func (s *AuthService) Update(ctx context.Context, id string, name *string, enabled *bool, key *string, plan []string, route []string, policy *KeyPolicy) (repository.APIKey, error) {
	item, err := s.repo.APIKeyByID(ctx, id)
	if err != nil {
		return repository.APIKey{}, err
	}
	if item.Role != "user" {
		return repository.APIKey{}, repository.ErrNotFound
	}
	if name != nil {
		item.Name, err = s.availableName(ctx, *name, id)
		if err != nil {
			return repository.APIKey{}, err
		}
	}
	if key != nil && strings.TrimSpace(*key) != "" {
		if err := s.validateUserKey(ctx, *key, id); err != nil {
			return repository.APIKey{}, err
		}
		s.protectKey(&item, *key)
	}
	if enabled != nil {
		item.Enabled = *enabled
	}
	if plan != nil {
		normalizedPlans, err := NormalizePlans(plan)
		if err != nil {
			return repository.APIKey{}, err
		}
		item.Plan = keyPlans(normalizedPlans)
	}
	if route != nil {
		normalizedRoutes, err := NormalizeRoutes(route)
		if err != nil {
			return repository.APIKey{}, err
		}
		item.Route = strings.Join(normalizedRoutes, ",")
	}
	if err := policy.Apply(&item); err != nil {
		return repository.APIKey{}, err
	}
	err = s.repo.SaveAPIKey(ctx, item)
	s.clearKeys()
	return item, err
}

func (s *AuthService) Delete(ctx context.Context, id string) error {
	item, err := s.repo.APIKeyByID(ctx, id)
	if err != nil {
		return err
	}
	if item.Role != "user" {
		return repository.ErrNotFound
	}
	err = s.repo.DeleteAPIKey(ctx, id)
	s.clearKeys()
	return err
}

func (s *AuthService) validateUserKey(ctx context.Context, key, excludeID string) error {
	switch {
	case repository.IsHashedAPIKey(key):
		return &KeyFieldError{Field: "key", message: "请输入密钥原文"}
	case len(key) > 255:
		return &KeyFieldError{Field: "key", message: "密钥长度不能超过 255 字节"}
	case key == s.adminKey:
		return &KeyFieldError{Field: "key", message: "不能使用管理员密钥，请换一个密钥"}
	}
	exists, err := s.repo.APIKeyExists(ctx, key, excludeID)
	if err != nil {
		return err
	}
	if exists {
		return &KeyFieldError{Field: "key", message: "此密钥已存在，请换一个密钥"}
	}
	return nil
}

func (s *AuthService) availableName(ctx context.Context, name string, excludeID string) (string, error) {
	if name != "" {
		exists, err := s.repo.APIKeyNameExists(ctx, name, "user", excludeID)
		if err != nil {
			return "", err
		}
		if exists {
			return "", &KeyFieldError{Field: "name", message: "名称已存在。请换一个名称，或在列表中编辑已有密钥。"}
		}
		return name, nil
	}
	name = "普通用户"
	for suffix := 2; ; suffix++ {
		exists, err := s.repo.APIKeyNameExists(ctx, name, "user", excludeID)
		if err != nil || !exists {
			return name, err
		}
		name = "普通用户 " + strconv.Itoa(suffix)
	}
}
