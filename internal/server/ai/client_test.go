package ai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestOpenAIClient_StreamChat_TextAndUsage(t *testing.T) {
	t.Parallel()

	var authHeader string
	var gotPath string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader = r.Header.Get("Authorization")
		gotPath = r.URL.Path

		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		chunks := []string{
			`{"id":"chatcmpl-1","model":"deepseek-chat","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"先查磁盘"},"finish_reason":null}]}`,
			`{"id":"chatcmpl-1","model":"deepseek-chat","choices":[{"index":0,"delta":{"content":"正在"},"finish_reason":null}]}`,
			`{"id":"chatcmpl-1","model":"deepseek-chat","choices":[{"index":0,"delta":{"content":"排查中。"},"finish_reason":"stop"}]}`,
			`{"id":"chatcmpl-1","model":"deepseek-chat","choices":[],"usage":{"prompt_tokens":12,"completion_tokens":8,"total_tokens":20}}`,
		}
		for _, c := range chunks {
			fmt.Fprintf(w, "data: %s\n\n", c)
			if flusher != nil {
				flusher.Flush()
			}
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer srv.Close()

	client, err := NewOpenAIClient(ClientConfig{
		BaseURL: srv.URL + "/v1/",
		APIKey:  "sk-test-secret",
		ModelID: "deepseek-chat",
	})
	if err != nil {
		t.Fatalf("NewOpenAIClient failed: %v", err)
	}

	var deltas []StreamDelta
	resp, err := client.StreamChat(context.Background(), ChatRequest{
		Messages: []ChatMessage{{Role: "user", Content: "check disk"}},
	}, func(d StreamDelta) {
		deltas = append(deltas, d)
	})
	if err != nil {
		t.Fatalf("StreamChat failed: %v", err)
	}

	if gotPath != "/v1/chat/completions" {
		t.Fatalf("request path = %q, want /v1/chat/completions", gotPath)
	}
	if authHeader != "Bearer sk-test-secret" {
		t.Fatalf("Authorization = %q", authHeader)
	}
	if resp.Content != "正在排查中。" {
		t.Fatalf("Content = %q, want %q", resp.Content, "正在排查中。")
	}
	if resp.ReasoningContent != "先查磁盘" {
		t.Fatalf("ReasoningContent = %q, want %q", resp.ReasoningContent, "先查磁盘")
	}
	if resp.FinishReason != "stop" {
		t.Fatalf("FinishReason = %q, want stop", resp.FinishReason)
	}
	if resp.Usage == nil || resp.Usage.TotalTokens != 20 {
		t.Fatalf("unexpected Usage: %+v", resp.Usage)
	}
	if len(deltas) != 3 {
		t.Fatalf("got %d deltas, want 3", len(deltas))
	}
}

func TestOpenAIClient_StreamChat_MultiToolCallsFragmented(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")

		chunks := []string{
			`{"id":"c1","choices":[{"index":0,"delta":{"role":"assistant","content":"并发排查两台机器。"}}]}`,
			`{"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"exec","arguments":"{\"node_id\":\"node_1\","}}]}}]}`,
			`{"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_b","type":"function","function":{"name":"execute_command","arguments":"{\"node_id\":\"node_2\""}}]}}]}`,
			`{"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"ute_command","arguments":"\"command\":\"df -h\",\"reason\":\"检查磁盘\"}"}}]}}]}`,
			`{"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"arguments":",\"command\":\"free -m\",\"reason\":\"检查内存\"}"}}]},"finish_reason":"tool_calls"}]}`,
		}
		for _, c := range chunks {
			fmt.Fprintf(w, "data:%s\n\n", c) // no space after data:
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	client, err := NewOpenAIClient(ClientConfig{
		BaseURL: srv.URL + "/v1/chat/completions",
		APIKey:  "sk-test",
		ModelID: "gpt-4o-mini",
	})
	if err != nil {
		t.Fatalf("NewOpenAIClient failed: %v", err)
	}

	resp, err := client.StreamChat(context.Background(), ChatRequest{
		Messages: []ChatMessage{{Role: "user", Content: "check"}},
		Tools:    []ToolDefinition{ExecuteCommandTool()},
	}, nil)
	if err != nil {
		t.Fatalf("StreamChat failed: %v", err)
	}

	if resp.Content != "并发排查两台机器。" {
		t.Fatalf("Content = %q", resp.Content)
	}
	if resp.FinishReason != "tool_calls" {
		t.Fatalf("FinishReason = %q", resp.FinishReason)
	}
	if len(resp.ToolCalls) != 2 {
		t.Fatalf("len(ToolCalls) = %d, want 2", len(resp.ToolCalls))
	}

	if resp.ToolCalls[0].ID != "call_a" || resp.ToolCalls[0].Function.Name != "execute_command" {
		t.Fatalf("ToolCalls[0] = %+v", resp.ToolCalls[0])
	}
	args0, err := ParseExecuteCommandArgs(resp.ToolCalls[0].Function.Arguments)
	if err != nil || args0.NodeID != "node_1" || args0.Command != "df -h" {
		t.Fatalf("args0 = %+v, err=%v", args0, err)
	}

	if resp.ToolCalls[1].ID != "call_b" || resp.ToolCalls[1].Function.Name != "execute_command" {
		t.Fatalf("ToolCalls[1] = %+v", resp.ToolCalls[1])
	}
	args1, err := ParseExecuteCommandArgs(resp.ToolCalls[1].Function.Arguments)
	if err != nil || args1.NodeID != "node_2" || args1.Command != "free -m" {
		t.Fatalf("args1 = %+v, err=%v", args1, err)
	}
}

func TestOpenAIClient_StreamChat_NonStreamJSONFallback(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":    "cmpl-json",
			"model": "qwen-plus",
			"choices": []map[string]any{
				{
					"index": 0,
					"message": map[string]any{
						"role":    "assistant",
						"content": "完成",
					},
					"finish_reason": "stop",
				},
			},
		})
	}))
	defer srv.Close()

	client, err := NewOpenAIClient(ClientConfig{
		BaseURL: srv.URL,
		APIKey:  "sk-test",
		ModelID: "qwen-plus",
	})
	if err != nil {
		t.Fatalf("NewOpenAIClient failed: %v", err)
	}

	var deltaCount int
	resp, err := client.StreamChat(context.Background(), ChatRequest{
		Messages: []ChatMessage{{Role: "user", Content: "hi"}},
	}, func(d StreamDelta) {
		deltaCount++
	})
	if err != nil {
		t.Fatalf("StreamChat failed: %v", err)
	}
	if resp.Content != "完成" || deltaCount != 1 {
		t.Fatalf("resp=%+v deltaCount=%d", resp, deltaCount)
	}
}

func TestOpenAIClient_StreamChat_APIErrorAndCancel(t *testing.T) {
	t.Parallel()

	secretKey := "sk-super-secret-value"
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"error":{"message":"invalid api key","type":"invalid_request_error","code":"invalid_api_key"}}`))
	}))
	defer errSrv.Close()

	client, err := NewOpenAIClient(ClientConfig{
		BaseURL: errSrv.URL,
		APIKey:  secretKey,
		ModelID: "gpt-4o",
	})
	if err != nil {
		t.Fatalf("NewOpenAIClient failed: %v", err)
	}

	_, err = client.StreamChat(context.Background(), ChatRequest{
		Messages: []ChatMessage{{Role: "user", Content: "hi"}},
	}, nil)
	if err == nil {
		t.Fatalf("expected error on 401")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusUnauthorized || apiErr.Code != "invalid_api_key" {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.Contains(err.Error(), secretKey) {
		t.Fatalf("error leaked secret api key")
	}

	// Context cancellation on hanging stream.
	hangSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		fmt.Fprint(w, "data: {\"id\":\"1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"part\"}}]}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		<-r.Context().Done()
	}))
	defer hangSrv.Close()

	hangClient, err := NewOpenAIClient(ClientConfig{
		BaseURL: hangSrv.URL,
		APIKey:  "sk-ok",
		ModelID: "gpt-4o",
	})
	if err != nil {
		t.Fatalf("NewOpenAIClient failed: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	_, err = hangClient.StreamChat(ctx, ChatRequest{
		Messages: []ChatMessage{{Role: "user", Content: "hi"}},
	}, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}
}

func TestOpenAIClient_TestConnection(t *testing.T) {
	t.Parallel()

	t.Run("tool_calling_supported", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":    "t1",
				"model": "gpt-4o-mini",
				"choices": []map[string]any{
					{
						"index": 0,
						"message": map[string]any{
							"role": "assistant",
							"tool_calls": []map[string]any{
								{
									"id":   "call_ping",
									"type": "function",
									"function": map[string]any{
										"name":      "ping",
										"arguments": "{}",
									},
								},
							},
						},
						"finish_reason": "tool_calls",
					},
				},
			})
		}))
		defer srv.Close()

		c, _ := NewOpenAIClient(ClientConfig{BaseURL: srv.URL, APIKey: "k", ModelID: "gpt-4o-mini"})
		res, err := c.TestConnection(context.Background())
		if err != nil {
			t.Fatalf("TestConnection failed: %v", err)
		}
		if !res.OK || !res.ToolCallingSupported {
			t.Fatalf("unexpected result: %+v", res)
		}
	})

	t.Run("tools_rejected_400_fallback_plain", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if n == 1 {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"tools are not supported"}}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":    "t2",
				"model": "legacy-model",
				"choices": []map[string]any{
					{"index": 0, "message": map[string]any{"role": "assistant", "content": "OK"}, "finish_reason": "stop"},
				},
			})
		}))
		defer srv.Close()

		c, _ := NewOpenAIClient(ClientConfig{BaseURL: srv.URL, APIKey: "k", ModelID: "legacy-model"})
		res, err := c.TestConnection(context.Background())
		if err != nil {
			t.Fatalf("TestConnection failed: %v", err)
		}
		if !res.OK || res.ToolCallingSupported {
			t.Fatalf("expected OK=true ToolCallingSupported=false, got %+v", res)
		}
	})

	t.Run("auth_failed", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"bad token"}}`))
		}))
		defer srv.Close()

		c, _ := NewOpenAIClient(ClientConfig{BaseURL: srv.URL, APIKey: "bad", ModelID: "m"})
		_, err := c.TestConnection(context.Background())
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusUnauthorized {
			t.Fatalf("expected 401 APIError, got %v", err)
		}
	})
}
