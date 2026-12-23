package service

import (
	"bytes"
	"context"
	"errors"
	"image"
	"strings"
	"time"

	chatgpt "github.com/basketikun/chatgpt2api/internal/upstream"
	_ "golang.org/x/image/webp"
)

var ErrImageProbeUnavailable = errors.New("账号状态或并发限制不允许当前检测")
var ErrImageProbeInvalidRoute = errors.New("这个账号不支持指定的检测线路")
var ErrImageProbeFailed = errors.New("上游未返回可识别的图片")

type ImageProbeResult struct {
	Route  string `json:"route"`
	Format string `json:"format"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

func (s *AIService) ProbeImage(ctx context.Context, token, route string) (ImageProbeResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 150*time.Second)
	defer cancel()
	account, err := s.accounts.Account(ctx, token)
	if err != nil {
		return ImageProbeResult{}, err
	}
	if route != "web" && (route != "codex" || !account.IsCodex) {
		return ImageProbeResult{}, ErrImageProbeInvalidRoute
	}
	accountID := account.ID
	acquired, err := s.accounts.repo.TryAcquireImageProbe(ctx, accountID, max(1, s.config.Image.AccountConcurrency))
	if err != nil {
		return ImageProbeResult{}, err
	}
	if !acquired {
		return ImageProbeResult{}, ErrImageProbeUnavailable
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.accounts.repo.ReleaseImageAccountByID(cleanup, accountID)
	}()
	token, err = s.accounts.RefreshToken(ctx, account.AccessToken, false)
	if err != nil {
		return ImageProbeResult{}, ErrImageProbeFailed
	}
	if account, err = s.accounts.Account(ctx, token); err != nil {
		return ImageProbeResult{}, err
	}
	const prompt = "Draw a simple red circle on a white background."
	var data []byte
	if route == "codex" {
		data, err = chatgpt.NewCodexAPI(account.AccessToken, chatgpt.CodexBaseURL, account.Proxy, s.proxy).WithAccountID(account.AccountID).StartImageGen(ctx, prompt, s.config.Image.CodexModel, s.config.Image.CodexImageModel, nil, "1024x1024", "auto")
	} else {
		client := chatgpt.NewOpenAIBackendAPI(account.AccessToken, account.Proxy, s.proxy, s.config).WithAccountID(account.AccountID)
		message := map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": imagePrompt(prompt, "1024x1024", "auto")}}}
		var text strings.Builder
		var conversationID string
		conversationID, err = client.StartConversation(ctx, []map[string]any{message}, s.config.DefaultModel, "", []string{"picture_v2"}, false, func(value string) error {
			text.WriteString(value)
			return nil
		})
		if err == nil {
			var ids []string
			ids, err = client.PollImages(ctx, conversationID)
			if err == nil {
				data, err = client.Download(ctx, conversationID, ids[0])
			}
		}
	}
	if err != nil {
		return ImageProbeResult{}, ErrImageProbeFailed
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return ImageProbeResult{}, ErrImageProbeFailed
	}
	return ImageProbeResult{Route: route, Format: format, Width: cfg.Width, Height: cfg.Height}, nil
}
