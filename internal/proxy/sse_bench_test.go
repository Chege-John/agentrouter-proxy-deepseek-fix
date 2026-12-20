package proxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

func BenchmarkFrameClassifier(b *testing.B) {
	fixtures := map[string]string{
		"Responses": "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\n",
		"Chat":      "data: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\n",
		"Anthropic": "data: {\"type\":\"content_block_delta\",\"delta\":{\"text\":\"hello\"}}\n\n",
		"Reasoning": "data: {\"type\":\"response.reasoning_text.delta\",\"delta\":\"reasoning\"}\r\n\r\n",
		"Tool":      "data: {\"type\":\"response.function_call_arguments.delta\",\"delta\":\"some arguments\"}\n\n",
	}
	for name, event := range fixtures {
		b.Run(name, func(b *testing.B) {
			stream := []byte(strings.Repeat(event, 5000))
			b.SetBytes(int64(len(stream)))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				classifier := NewFrameClassifier(nil, nil)
				classifier.Analyze(stream)
				classifier.Flush()
			}
		})
	}
}

type benchmarkFragmentReader struct{ io.Reader }

func (r benchmarkFragmentReader) Read(p []byte) (int, error) {
	return r.Reader.Read(p[:min(len(p), 128)])
}

func BenchmarkPumpSSEFragmentedTool(b *testing.B) {
	wire := "data: {\"type\":\"response.function_call_arguments.delta\",\"delta\":\"" +
		strings.Repeat("x", 512<<10) + "\"}\n\r\n" +
		"data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":100,\"output_tokens\":10,\"input_tokens_details\":{\"cached_tokens\":30},\"output_tokens_details\":{\"reasoning_tokens\":2}}}}\r\n\r\n"
	b.SetBytes(int64(len(wire)))
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		res := PumpSSE(context.Background(), benchmarkStreamWriter{},
			io.NopCloser(benchmarkFragmentReader{strings.NewReader(wire)}),
			Options{IsSSE: true, Format: StreamOpenAI, Responses: true})
		if res.Error != "" || res.CacheRead != 30 || res.Reasoning != 2 {
			b.Fatalf("unexpected result %+v", res)
		}
	}
}

type benchmarkStreamWriter struct{}

func (benchmarkStreamWriter) Header() http.Header         { return nil }
func (benchmarkStreamWriter) WriteHeader(int)             {}
func (benchmarkStreamWriter) Write(p []byte) (int, error) { return len(p), nil }
func (benchmarkStreamWriter) Flush()                      {}

func BenchmarkPumpSSE(b *testing.B) {
	stream := strings.Repeat("data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\n", 1000) +
		"data: {\"type\":\"response.completed\"}\n\n"
	for _, concurrency := range []int{1, 4, 16, 32} {
		b.Run(fmt.Sprintf("concurrent-%d", concurrency), func(b *testing.B) {
			b.SetBytes(int64(len(stream) * concurrency))
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				results := make(chan Result, concurrency)
				for j := 0; j < concurrency; j++ {
					go func() {
						results <- PumpSSE(context.Background(), benchmarkStreamWriter{}, io.NopCloser(strings.NewReader(stream)),
							Options{IsSSE: true, Format: StreamOpenAI, Responses: true})
					}()
				}
				for j := 0; j < concurrency; j++ {
					if result := <-results; result.Error != "" {
						b.Fatal(result.Error)
					}
				}
			}
		})
	}
}

func BenchmarkPumpSSEThinkingFilter(b *testing.B) {
	wire := strings.Repeat("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"<think>private</think>visible\"}}]}\n\n", 1000) +
		"data: [DONE]\n\n"
	for _, enabled := range []bool{false, true} {
		b.Run(fmt.Sprintf("enabled=%t", enabled), func(b *testing.B) {
			b.SetBytes(int64(len(wire)))
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				result := PumpSSE(context.Background(), benchmarkStreamWriter{}, io.NopCloser(strings.NewReader(wire)),
					Options{IsSSE: true, Format: StreamOpenAI, StripThinkingTags: enabled})
				if result.Error != "" {
					b.Fatal(result.Error)
				}
			}
		})
	}
}
