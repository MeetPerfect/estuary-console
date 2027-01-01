package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/MeetPerfect/estuary-console/internal/domain"
)

type Input struct {
	Role         string
	Name         string
	Instructions string
	Prompt       string
	Context      string // prior agents' outputs, for the summarizer
	Attempt      int
	// OnDelta, when set, receives output text incrementally as it is
	// produced (token-by-token for LLM, chunked for Mock). The full
	// text is still returned in Output.
	OnDelta func(delta string)
}

type Output struct {
	Text             string
	PromptTokens     int
	CompletionTokens int
}

// Agent is the seam between the runner and any model backend.
// MockAgent runs offline; LLMAgent talks to an OpenAI-compatible API.
type Agent interface {
	Run(ctx context.Context, in Input) (Output, error)
}

func systemPrompt(role string) string {
	switch role {
	case domain.RoleAnalyst:
		return "你是一名分析师。针对用户的问题给出结构清晰、可执行的方案，先说结论，再说步骤和取舍。用中文回答。"
	case domain.RoleCritic:
		return "你是一名挑刺者。针对用户的问题，专门指出容易被忽略的风险、错误假设和失败模式，并给出对应的防范办法。用中文回答。"
	case domain.RoleSummarizer:
		return "你是一名总结者。综合分析师与挑刺者的意见，给出最终建议：结论、关键步骤、主要风险。不要简单复述，要做取舍。用中文回答。"
	default:
		return "你是一名有帮助的助手。用中文回答。"
	}
}

// MockAgent produces deterministic, role-flavoured output after a delay,
// so the whole pipeline can be exercised without any API key.
// Including "[fail-analyst]" / "[fail-critic]" / "[fail-summarizer]" in the
// prompt makes that agent fail on its first attempt (retry then succeeds),
// which is handy for demoing partial completion and retry.
type MockAgent struct{ Delay time.Duration }

func (m MockAgent) Run(ctx context.Context, in Input) (Output, error) {
	delay := m.Delay
	switch in.Role {
	case domain.RoleCritic:
		delay = delay * 3 / 2
	case domain.RoleSummarizer:
		delay = delay * 5 / 4
	}
	if in.Attempt <= 1 && strings.Contains(in.Prompt, "[fail-"+in.Role+"]") {
		select {
		case <-ctx.Done():
			return Output{}, ctx.Err()
		case <-time.After(delay):
		}
		return Output{}, fmt.Errorf("mock agent %s simulated failure", in.Role)
	}
	var text string
	switch in.Role {
	case domain.RoleAnalyst:
		text = fmt.Sprintf("【分析师 · Mock】针对「%s」：\n1. 先明确目标和约束，把问题拆成可验证的小步。\n2. 优先做最小可行版本，跑通后再迭代。\n3. 每一步都留验收标准，避免做到最后才发现方向错了。", in.Prompt)
	case domain.RoleCritic:
		name := in.Name
		if name == "" {
			name = "挑刺者"
		}
		text = fmt.Sprintf("【%s · Mock】针对「%s」，先泼三盆冷水：\n1. 范围容易膨胀，第一版必须砍到只剩核心路径。\n2. 外部依赖（接口、额度、网络）是最常见的翻车点，要有降级方案。\n3. 没有测试和日志，出了问题只能靠猜。", name, in.Prompt)
	case domain.RoleSummarizer:
		text = "【总结者 · Mock】综合各 Agent 的意见，最终建议：先用最小范围跑通核心路径，把外部依赖做成可替换的接口并准备降级；每一步配验收标准和测试，风险点提前写进清单而不是事后补救。\n\n—— 以下为 Agent 原始意见 ——\n" + in.Context
	default:
		name := in.Name
		if name == "" {
			name = "自定义 Agent"
		}
		text = fmt.Sprintf("【%s · Mock】针对「%s」：\n角色要求：%s\n请基于该要求给出清晰、可执行的意见。", name, in.Prompt, in.Instructions)
	}
	if in.Context != "" && (in.Role == domain.RoleAnalyst || in.Role == domain.RoleCritic) {
		text += "\n\n【回应对方上一轮】\n" + in.Context
	}
	if err := streamText(ctx, text, delay, in.OnDelta); err != nil {
		return Output{}, err
	}
	return Output{
		Text:             text,
		PromptTokens:     estimateTokens(in.Prompt + in.Context),
		CompletionTokens: estimateTokens(text),
	}, nil
}

// streamText emits text in small rune chunks spread over delay, so Mock
// mode demos the same incremental UI as a real streaming LLM.
func streamText(ctx context.Context, text string, delay time.Duration, onDelta func(string)) error {
	runes := []rune(text)
	const chunk = 4
	chunks := (len(runes) + chunk - 1) / chunk
	if chunks == 0 {
		chunks = 1
	}
	interval := delay / time.Duration(chunks)
	for i := 0; i < len(runes); i += chunk {
		if interval > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(interval):
			}
		} else if ctx.Err() != nil {
			return ctx.Err()
		}
		end := i + chunk
		if end > len(runes) {
			end = len(runes)
		}
		if onDelta != nil {
			onDelta(string(runes[i:end]))
		}
	}
	return nil
}

func estimateTokens(s string) int {
	n := utf8.RuneCountInString(s) / 2
	if n == 0 && s != "" {
		return 1
	}
	return n
}

// LLMAgent calls an OpenAI-compatible /chat/completions endpoint.
type LLMAgent struct {
	BaseURL   string
	APIKey    string
	Model     string
	MaxTokens int
	Client    *http.Client
}

func (a LLMAgent) Run(ctx context.Context, in Input) (Output, error) {
	user := in.Prompt
	if in.Context != "" {
		user = "原始问题：" + in.Prompt + "\n\n其他 Agent 的意见：\n" + in.Context
	}
	system := in.Instructions
	if system == "" {
		system = systemPrompt(in.Role)
	}
	body, err := json.Marshal(map[string]any{
		"model": a.Model,
		"messages": []map[string]string{
			{"role": "system", "content": system},
			{"role": "user", "content": user},
		},
		"max_tokens":     a.MaxTokens,
		"stream":         true,
		"stream_options": map[string]any{"include_usage": true},
	})
	if err != nil {
		return Output{}, err
	}
	url := strings.TrimRight(a.BaseURL, "/") + "/chat/completions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return Output{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+a.APIKey)

	client := a.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return Output{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return Output{}, fmt.Errorf("LLM API %s: %s", resp.Status, truncate(string(raw), 300))
	}
	// Some OpenAI-compatible providers ignore stream=true and return a
	// plain JSON body; handle that as a single delta.
	if !strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil {
			return Output{}, err
		}
		var parsed struct {
			Choices []struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			} `json:"choices"`
			Usage struct {
				PromptTokens     int `json:"prompt_tokens"`
				CompletionTokens int `json:"completion_tokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal(raw, &parsed); err != nil {
			return Output{}, fmt.Errorf("decode LLM response: %w", err)
		}
		if len(parsed.Choices) == 0 || strings.TrimSpace(parsed.Choices[0].Message.Content) == "" {
			return Output{}, fmt.Errorf("LLM API returned no content")
		}
		text := parsed.Choices[0].Message.Content
		if in.OnDelta != nil {
			in.OnDelta(text)
		}
		return Output{Text: text, PromptTokens: parsed.Usage.PromptTokens, CompletionTokens: parsed.Usage.CompletionTokens}, nil
	}
	return readStream(resp.Body, in.OnDelta)
}

// readStream consumes OpenAI-compatible SSE chunks:
// data: {"choices":[{"delta":{"content":"..."}}],"usage":{...}}
// terminated by data: [DONE]. Deltas are forwarded as they arrive.
func readStream(body io.Reader, onDelta func(string)) (Output, error) {
	var text strings.Builder
	var out Output
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			break
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
			Usage *struct {
				PromptTokens     int `json:"prompt_tokens"`
				CompletionTokens int `json:"completion_tokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return Output{}, fmt.Errorf("decode LLM stream chunk: %w", err)
		}
		if chunk.Usage != nil {
			out.PromptTokens = chunk.Usage.PromptTokens
			out.CompletionTokens = chunk.Usage.CompletionTokens
		}
		for _, choice := range chunk.Choices {
			if choice.Delta.Content == "" {
				continue
			}
			text.WriteString(choice.Delta.Content)
			if onDelta != nil {
				onDelta(choice.Delta.Content)
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return Output{}, err
	}
	if strings.TrimSpace(text.String()) == "" {
		return Output{}, fmt.Errorf("LLM API returned no content")
	}
	out.Text = text.String()
	return out, nil
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}
