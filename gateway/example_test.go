package gateway_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/gateway"
	"github.com/yanolja/ogem/openai"
)

func ExampleService_ChatCompletion() {
	tmpDir, err := os.MkdirTemp("", "ogem-example-a-*")
	if err != nil {
		panic(err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	ep := &mockEndpoint{providerName: "demo", regionName: "local"}
	svc, err := gateway.NewBuilder().
		WithConfig(&config.Config{
			AllowUnauthenticated: true,
			FileStorageDir:       tmpDir,
		}).
		WithEndpoint(ep, "demo-model").
		Build(context.Background())
	if err != nil {
		panic(err)
	}
	defer func() { _ = svc.Close(context.Background()) }()

	prompt := "Hello from Go"
	resp, err := svc.ChatCompletion(context.Background(), &openai.ChatCompletionRequest{
		Model: "demo-model",
		Messages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{String: &prompt}},
		},
	})
	if err != nil {
		panic(err)
	}
	fmt.Println(*resp.Choices[0].Message.Content.String)
	// Output:
	// reply:demo:local:demo-model
}

func ExampleService_HTTPClient() {
	tmpDir, err := os.MkdirTemp("", "ogem-example-b-*")
	if err != nil {
		panic(err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	ep := &mockEndpoint{providerName: "demo", regionName: "local"}
	svc, err := gateway.NewBuilder().
		WithConfig(&config.Config{
			AllowUnauthenticated: true,
			FileStorageDir:       tmpDir,
		}).
		WithEndpoint(ep, "demo-model").
		Build(context.Background())
	if err != nil {
		panic(err)
	}
	defer func() { _ = svc.Close(context.Background()) }()

	// Zero TCP sockets: requests execute directly in memory via svc.HTTPClient().
	req, err := http.NewRequestWithContext(
		context.Background(),
		http.MethodPost,
		"http://ogem.local/api/v1/chat/completions",
		strings.NewReader(`{"model":"demo-model","messages":[{"role":"user","content":"hi"}]}`),
	)
	if err != nil {
		panic(err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := svc.HTTPClient().Do(req)
	if err != nil {
		panic(err)
	}
	defer func() { _ = resp.Body.Close() }()

	var parsed openai.ChatCompletionResponse
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		panic(err)
	}
	fmt.Println(resp.StatusCode, *parsed.Choices[0].Message.Content.String)
	// Output:
	// 200 reply:demo:local:demo-model
}

func ExampleService_Start() {
	tmpDir, err := os.MkdirTemp("", "ogem-example-c-*")
	if err != nil {
		panic(err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	svc, err := gateway.NewBuilder().
		WithConfig(&config.Config{
			AllowUnauthenticated: true,
			FileStorageDir:       tmpDir,
		}).
		WithListenAddr("127.0.0.1:0").
		Build(context.Background())
	if err != nil {
		panic(err)
	}
	defer func() { _ = svc.Close(context.Background()) }()

	baseURL, err := svc.Start(context.Background())
	if err != nil {
		panic(err)
	}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, baseURL+"/healthz", nil)
	if err != nil {
		panic(err)
	}
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		panic(err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	fmt.Println(resp.StatusCode)
	// Output:
	// 200
}

func ExampleNewInProcessRoundTripper() {
	rt := gateway.NewInProcessRoundTripper(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, "ok")
	}))
	client := &http.Client{Transport: rt}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://in-process.ogem.local/ping", nil)
	if err != nil {
		panic(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		panic(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	fmt.Println(resp.StatusCode, string(body))
	// Output:
	// 200 ok
}
