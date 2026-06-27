package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"strings"
	"time"
)

// routeDecision is the subset of mm-route's JSON output that mm-review needs to
// construct the model API call (DESIGN.md Section 3 output contract).
type routeDecision struct {
	Model     string            `json:"model"`
	Provider  string            `json:"provider"`
	Endpoint  string            `json:"endpoint"`
	AuthType  string            `json:"auth_type"`
	Env       map[string]string `json:"env"`
	MaxTokens int               `json:"max_tokens"`
}

// runRoute invokes the sibling mm-route binary for the review role and parses
// its JSON output. mm-route may not exist on PATH yet; absence is reported with
// a clear, actionable error.
func runRoute(extraArgs ...string) (routeDecision, error) {
	args := append([]string{"--role=review", "--format=json"}, extraArgs...)
	cmd := exec.Command("mm-route", args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		var execErr *exec.Error
		if errors.As(err, &execErr) {
			return routeDecision{}, fmt.Errorf(
				"mm-route not found on PATH: %w (mm-review needs mm-route --role=review to pick the review model)", err)
		}
		return routeDecision{}, fmt.Errorf("mm-route failed: %v: %s", err, strings.TrimSpace(stderr.String()))
	}
	var rd routeDecision
	if err := json.Unmarshal(stdout.Bytes(), &rd); err != nil {
		return routeDecision{}, fmt.Errorf("parsing mm-route output: %w", err)
	}
	if rd.Model == "" || rd.Endpoint == "" {
		return routeDecision{}, errors.New("mm-route returned no model/endpoint for role=review")
	}
	return rd, nil
}

// bearerToken extracts the auth token from the route decision's env map. The
// env map carries one provider key (e.g. TOKENROUTER_API_KEY / PIONEER_API_KEY);
// we use its single value as the Bearer token for the OpenAI-compatible call.
func bearerToken(rd routeDecision) string {
	// Prefer a value whose key looks like an API key, else take any non-empty.
	for k, v := range rd.Env {
		if v != "" && strings.Contains(strings.ToUpper(k), "API_KEY") {
			return v
		}
	}
	for _, v := range rd.Env {
		if v != "" {
			return v
		}
	}
	return ""
}

// OpenAI-compatible chat/completions request/response shapes (minimal).
type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatRequest struct {
	Model           string         `json:"model"`
	Messages        []chatMessage  `json:"messages"`
	ResponseFormat  map[string]any `json:"response_format,omitempty"`
	Temperature     float64        `json:"temperature"`
	MaxTokens       int            `json:"max_tokens,omitempty"`
	ReasoningEffort string         `json:"reasoning_effort,omitempty"`
}

type chatResponse struct {
	Choices []struct {
		Message chatMessage `json:"message"`
	} `json:"choices"`
}

// retryableError wraps a 5xx response so the caller can retry with --avoid.
type retryableError struct {
	statusCode int
	model      string
	body       string
}

func (e *retryableError) Error() string {
	return fmt.Sprintf("review model %s returned %d: %s", e.model, e.statusCode, e.body)
}

// liveModelCall is the production modelFunc. It routes via mm-route, then POSTs
// an OpenAI-compatible chat/completions request to the returned endpoint using
// the env-supplied Bearer token, and parses the model's JSON result. On 5xx it
// retries once via mm-route --avoid to pick a different provider.
func liveModelCall(sysPrompt, diff, question string) (modelResult, error) {
	rd, err := runRoute()
	if err != nil {
		return modelResult{}, err
	}

	result, err := httpReviewCall(sysPrompt, diff, question, rd)
	if err == nil {
		return result, nil
	}
	var retry *retryableError
	if !errors.As(err, &retry) {
		return modelResult{}, err
	}

	rd2, routeErr := runRoute("--avoid=" + rd.Provider)
	if routeErr != nil {
		return modelResult{}, err
	}
	result, retryErr := httpReviewCall(sysPrompt, diff, question, rd2)
	if retryErr != nil {
		return modelResult{}, err
	}
	return result, nil
}

// httpReviewCall executes a single OpenAI-compatible chat/completions call.
func httpReviewCall(sysPrompt, diff, question string, rd routeDecision) (modelResult, error) {
	token := bearerToken(rd)
	if token == "" {
		return modelResult{}, fmt.Errorf("mm-route returned no auth token in env for provider %q", rd.Provider)
	}

	maxTokens := rd.MaxTokens
	if maxTokens == 0 {
		maxTokens = 16384
	}

	user := buildUserMessage(diff, question)
	reqBody := chatRequest{
		Model: rd.Model,
		Messages: []chatMessage{
			{Role: "system", Content: sysPrompt},
			{Role: "user", Content: user},
		},
		ResponseFormat:  map[string]any{"type": "json_object"},
		Temperature:     0,
		MaxTokens:       maxTokens,
		ReasoningEffort: "none",
	}
	body, err := json.Marshal(reqBody)
	if err != nil {
		return modelResult{}, err
	}

	url := strings.TrimRight(rd.Endpoint, "/") + "/chat/completions"
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return modelResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)

	client := &http.Client{Timeout: 120 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return modelResult{}, fmt.Errorf("review model call to %s: %w", rd.Provider, err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return modelResult{}, err
	}
	if resp.StatusCode >= 500 {
		return modelResult{}, &retryableError{
			statusCode: resp.StatusCode,
			model:      rd.Model,
			body:       strings.TrimSpace(string(respBody)),
		}
	}
	if resp.StatusCode != http.StatusOK {
		return modelResult{}, fmt.Errorf("review model %s returned %d: %s",
			rd.Model, resp.StatusCode, strings.TrimSpace(string(respBody)))
	}

	var cr chatResponse
	if err := json.Unmarshal(respBody, &cr); err != nil {
		return modelResult{}, fmt.Errorf("parsing model response: %w", err)
	}
	if len(cr.Choices) == 0 {
		return modelResult{}, errors.New("review model returned no choices")
	}
	return parseModelContent(cr.Choices[0].Message.Content)
}

// buildUserMessage frames the diff as ground truth and appends the optional
// reviewer question.
func buildUserMessage(diff, question string) string {
	var b strings.Builder
	if q := strings.TrimSpace(question); q != "" {
		b.WriteString("Focus your review on this question: ")
		b.WriteString(q)
		b.WriteString("\n\n")
	}
	b.WriteString("Review the following git diff. This is the ground truth.\n\n<worktree>\n")
	b.WriteString(diff)
	b.WriteString("\n</worktree>\n")
	return b.String()
}

// parseModelContent decodes the model's textual content into a modelResult. It
// tolerates a fenced ```json block by extracting the first {...} object.
func parseModelContent(content string) (modelResult, error) {
	s := strings.TrimSpace(content)
	if i := strings.Index(s, "{"); i >= 0 {
		if j := strings.LastIndex(s, "}"); j >= i {
			s = s[i : j+1]
		}
	}
	var mr modelResult
	if err := json.Unmarshal([]byte(s), &mr); err != nil {
		return modelResult{}, fmt.Errorf("parsing review JSON from model: %w", err)
	}
	return mr, nil
}
