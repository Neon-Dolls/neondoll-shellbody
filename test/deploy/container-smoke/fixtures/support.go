//go:build ignore

package main

import (
	"encoding/json"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
)

type key = map[string]any

var called atomic.Bool

func model(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Messages []struct{ Role, Content string }
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid model request", 400)
		return
	}
	reply := `{"summary":"isolated smoke check","matters":false,"reason":"no follow-up needed"}`
	hasTool, gotResult := false, false
	for _, m := range req.Messages {
		if strings.Contains(m.Content, "Tool result") && strings.Contains(m.Content, "SMOKE_BODY_RESULT_61A7") {
			gotResult = true
		}
		if m.Role == "system" && strings.Contains(m.Content, "process__run") {
			hasTool = true
		}
	}
	if gotResult {
		log.Print("Core received SMOKE_BODY_RESULT_61A7")
	}
	_, armed := os.Stat("/state/dispatch")
	if armed == nil && !called.Load() && !gotResult {
		reply = `{"summary":"isolated smoke check","matters":true,"reason":"run the armed fixture"}`
		if hasTool && called.CompareAndSwap(false, true) {
			log.Print("model selected process__run for detached fixture")
			reply = "TOOL_CALL: process__run\nARGUMENTS:\n{\"command\":\"/usr/local/bin/smoke-fixture\",\"args\":[]}"
		}
	}
	for i := len(req.Messages) - 1; i >= 0; i-- {
		m := req.Messages[i]
		if m.Role != "user" {
			continue
		}
		if !strings.HasPrefix(reply, "TOOL_CALL:") && strings.TrimSpace(m.Content) == "smoke-after-restart" {
			reply = "smoke-reply-after-restart"
			break
		}
		if !strings.HasPrefix(reply, "TOOL_CALL:") && strings.TrimSpace(m.Content) == "smoke-before-restart" {
			reply = "smoke-reply-before-restart"
			break
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(key{"choices": []key{{"message": key{"role": "assistant", "content": reply}, "finish_reason": "stop"}}})
}
func main() {
	upstream, _ := url.Parse("http://127.0.0.1:8080")
	go func() { log.Fatal(http.ListenAndServe("127.0.0.1:8081", http.HandlerFunc(model))) }()
	log.Fatal(http.ListenAndServeTLS(":8443", "/state/tls.crt", "/state/tls.key", httputil.NewSingleHostReverseProxy(upstream)))
}
