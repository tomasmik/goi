package examplegen

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	DefaultTimeout           = 60 * time.Second
	maxResponseBytes         = 256 << 10
	maxExpressionRunes       = 256
	maxPronunciationRunes    = 256
	maxMeaningsRunes         = 2000
	maxSentenceRunes         = 2000
	maxTranslationRunes      = 2000
	maxTranslationInputRunes = 8000
	maxTargetSurfaceRunes    = 256
	maxProvenanceRunes       = 200
	maxInstructionRunes      = 4000
	maxBaseURLRunes          = 2048
	maxAPIKeyBytes           = 8192
)

type Config struct {
	BaseURL      string
	Model        string
	APIKey       string
	Instructions Instructions
	HTTPClient   *http.Client
	Timeout      time.Duration
}

type Client struct {
	endpoint                string
	provider                string
	model                   string
	apiKey                  string
	generationInstructions  string
	translationInstructions string
	httpClient              *http.Client
	timeout                 time.Duration
}

type Generator interface {
	Available() bool
	Generate(context.Context, Request) (Example, error)
}

type Translator interface {
	TranslationAvailable() bool
	Translate(context.Context, string) (Translation, error)
}

type Request struct {
	Expression    string
	Pronunciation string
	Meanings      []string
	Sentence      string
}

type Example struct {
	Sentence      string
	Translation   string
	TargetSurface string
	Provider      string
	Model         string
}

type Translation struct {
	Text     string
	Provider string
	Model    string
}

func New(config Config) (*Client, error) {
	baseURL, parsed, err := normalizeBaseURL(config.BaseURL)
	if err != nil {
		return nil, fmt.Errorf("validate base URL: %w", err)
	}
	model := strings.TrimSpace(config.Model)
	if model == "" {
		return nil, errors.New("model is required")
	}
	if err := validateSingleLine(model, maxProvenanceRunes, "model"); err != nil {
		return nil, err
	}
	if err := validateSingleLine(parsed.Host, maxProvenanceRunes, "provider"); err != nil {
		return nil, err
	}
	if strings.EqualFold(parsed.Hostname(), "openrouter.ai") {
		if parsed.Path != "/api/v1" {
			return nil, errors.New("OpenRouter base URL must be https://openrouter.ai/api/v1")
		}
		if !strings.Contains(model, "/") {
			return nil, errors.New("OpenRouter model must include its provider, such as openai/gpt-4o-mini")
		}
		if strings.TrimSpace(config.APIKey) == "" {
			return nil, errors.New("OpenRouter API key is required")
		}
	}
	if len(config.APIKey) > maxAPIKeyBytes {
		return nil, errors.New("API key is too long")
	}
	if strings.ContainsAny(config.APIKey, "\r\n") {
		return nil, errors.New("API key must be a single line")
	}
	if config.Timeout < 0 {
		return nil, errors.New("timeout must not be negative")
	}
	instructions, err := normalizeInstructions(config.Instructions)
	if err != nil {
		return nil, err
	}
	timeout := config.Timeout
	if timeout == 0 {
		timeout = DefaultTimeout
	}
	baseHTTPClient := config.HTTPClient
	if baseHTTPClient == nil {
		baseHTTPClient = http.DefaultClient
	}
	httpClient := *baseHTTPClient
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}

	return &Client{
		endpoint:                baseURL + "/chat/completions",
		provider:                parsed.Host,
		model:                   model,
		apiKey:                  config.APIKey,
		generationInstructions:  generationInstructions(instructions),
		translationInstructions: translationInstructions(instructions.Translation),
		httpClient:              &httpClient,
		timeout:                 timeout,
	}, nil
}

func (c *Client) Generate(ctx context.Context, request Request) (Example, error) {
	input, err := validateRequest(request)
	if err != nil {
		return Example{}, err
	}

	inputJSON, err := json.Marshal(input)
	if err != nil {
		return Example{}, fmt.Errorf("encode generation input: %w", err)
	}
	content, err := c.complete(ctx, "generation", c.generationInstructions, string(inputJSON))
	if err != nil {
		return Example{}, err
	}
	example, err := parseExample(content)
	if err != nil {
		return Example{}, fmt.Errorf("validate generated example: %w", err)
	}
	example.Provider = c.provider
	example.Model = c.model
	return example, nil
}

func (c *Client) Translate(ctx context.Context, text string) (Translation, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return Translation{}, errors.New("text is required")
	}
	if utf8.RuneCountInString(text) > maxTranslationInputRunes {
		return Translation{}, errors.New("text is too long")
	}
	if err := validateText(text, "text"); err != nil {
		return Translation{}, err
	}
	input, err := json.Marshal(struct {
		Text string `json:"text"`
	}{Text: text})
	if err != nil {
		return Translation{}, fmt.Errorf("encode translation input: %w", err)
	}
	content, err := c.complete(ctx, "translation", c.translationInstructions, string(input))
	if err != nil {
		return Translation{}, err
	}
	var result struct {
		Translation string `json:"translation"`
	}
	if err := decodeStrictJSON(content, &result); err != nil {
		return Translation{}, fmt.Errorf("validate translation: %w", err)
	}
	result.Translation = strings.TrimSpace(result.Translation)
	if result.Translation == "" {
		return Translation{}, errors.New("translation is empty")
	}
	if utf8.RuneCountInString(result.Translation) > maxTranslationInputRunes {
		return Translation{}, errors.New("translation is too long")
	}
	if err := validateText(result.Translation, "translation"); err != nil {
		return Translation{}, err
	}
	return Translation{Text: result.Translation, Provider: c.provider, Model: c.model}, nil
}

func (c *Client) complete(ctx context.Context, operation, instructions, input string) (string, error) {
	body, err := json.Marshal(chatRequest{
		Model: c.model,
		Messages: []chatMessage{
			{Role: "system", Content: instructions},
			{Role: "user", Content: input},
		},
		ResponseFormat: responseFormat{Type: "json_object"},
	})
	if err != nil {
		return "", fmt.Errorf("encode %s request: %w", operation, err)
	}
	requestContext, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	httpRequest, err := http.NewRequestWithContext(requestContext, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("create %s request: %w", operation, err)
	}
	httpRequest.Header.Set("Content-Type", "application/json")
	httpRequest.Header.Set("Accept", "application/json")
	if c.apiKey != "" {
		httpRequest.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	response, err := c.httpClient.Do(httpRequest)
	if err != nil {
		return "", fmt.Errorf("send %s request: %w", operation, err)
	}
	defer response.Body.Close()
	content, readErr := readResponse(response.Body, operation)
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		message := ""
		if readErr == nil {
			message = providerErrorMessage(content, response.Header.Get("Content-Type"))
		}
		return "", providerStatusError(operation, response.StatusCode, message)
	}
	if readErr != nil {
		return "", readErr
	}
	var result chatResponse
	if err := json.Unmarshal(content, &result); err != nil {
		return "", fmt.Errorf("decode %s response: %w", operation, err)
	}
	if len(result.Choices) == 0 {
		return "", fmt.Errorf("%s response did not contain a choice", operation)
	}
	if result.Choices[0].Error != nil {
		message := safeProviderMessage(result.Choices[0].Error.Message)
		if message == "" {
			return "", fmt.Errorf("%s provider failed", operation)
		}
		return "", fmt.Errorf("%s provider failed: %s", operation, message)
	}
	return result.Choices[0].Message.Content, nil
}

func readResponse(body io.Reader, operation string) ([]byte, error) {
	content, err := io.ReadAll(io.LimitReader(body, maxResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %s response: %w", operation, err)
	}
	if len(content) > maxResponseBytes {
		return nil, fmt.Errorf("%s response is too large", operation)
	}
	if !utf8.Valid(content) {
		return nil, fmt.Errorf("%s response is not valid UTF-8", operation)
	}
	return content, nil
}

func providerStatusError(operation string, statusCode int, message string) error {
	statusText := http.StatusText(statusCode)
	if statusText == "" {
		return fmt.Errorf("%s provider returned HTTP %d", operation, statusCode)
	}
	if message == "" {
		return fmt.Errorf("%s provider returned HTTP %d %s", operation, statusCode, statusText)
	}
	return fmt.Errorf("%s provider returned HTTP %d %s: %s", operation, statusCode, statusText, message)
}

func providerErrorMessage(content []byte, contentType string) string {
	if !strings.Contains(strings.ToLower(contentType), "json") {
		return ""
	}
	var response struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(content, &response); err != nil {
		return ""
	}
	return safeProviderMessage(response.Error.Message)
}

func safeProviderMessage(value string) string {
	message := strings.Join(strings.Fields(value), " ")
	if message == "" || utf8.RuneCountInString(message) > 300 {
		return ""
	}
	if err := validateSingleLine(message, 300, "provider error"); err != nil {
		return ""
	}
	return message
}

type chatRequest struct {
	Model          string         `json:"model"`
	Messages       []chatMessage  `json:"messages"`
	ResponseFormat responseFormat `json:"response_format"`
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type responseFormat struct {
	Type string `json:"type"`
}

type chatResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error,omitempty"`
	} `json:"choices"`
}

func normalizeBaseURL(value string) (string, *url.URL, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", nil, errors.New("base URL is required")
	}
	if utf8.RuneCountInString(value) > maxBaseURLRunes {
		return "", nil, errors.New("base URL is too long")
	}
	parsed, err := url.Parse(value)
	if err != nil {
		return "", nil, err
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", nil, errors.New("base URL must use http or https")
	}
	if parsed.Hostname() == "" || parsed.User != nil || parsed.Opaque != "" {
		return "", nil, errors.New("base URL must be absolute and omit user information")
	}
	if parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
		return "", nil, errors.New("base URL must not contain a query or fragment")
	}
	if parsed.Scheme == "http" && !isLoopback(parsed.Hostname()) {
		return "", nil, errors.New("base URL must use HTTPS unless the host is loopback")
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	parsed.RawPath = strings.TrimRight(parsed.RawPath, "/")
	return parsed.String(), parsed, nil
}

func isLoopback(host string) bool {
	if strings.EqualFold(strings.TrimSuffix(host, "."), "localhost") {
		return true
	}
	address := net.ParseIP(host)
	return address != nil && address.IsLoopback()
}
