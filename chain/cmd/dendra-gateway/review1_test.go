package main

import (
	"bytes"
	"net/http"
	"os"
	"strings"
	"testing"
)

func TestReviewEmptyEnvironment(t *testing.T) {
	t.Setenv("DENDRA_FREE_TIER", "")
	cfg, err := loadConfig(os.Getenv, os.LookupEnv)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.freeTier {
		t.Fatal("empty free tier enabled")
	}
}

func TestReviewTruthyStream(t *testing.T) {
	url, jobs := failureBench(t)
	jobs.reply = &jobResult{JID: "j", Answer: strPtr("answer")}
	req, _ := http.NewRequest("POST", url+"/v1/chat/completions", bytes.NewBufferString(`{"messages":[],"stream":"yes"}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("content type: %s", resp.Header.Get("Content-Type"))
	}
}

func TestReviewNonObjectMessage(t *testing.T) {
	url, _ := failureBench(t)
	req, _ := http.NewRequest("POST", url+"/v1/chat/completions", bytes.NewBufferString(`{"messages":[1]}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err == nil {
		resp.Body.Close()
		t.Fatal("non-object message produced response")
	}
}

func TestReviewEmptyNumericEnvironment(t *testing.T) {
	t.Setenv("DENDRA_MAX_BODY", "")
	if _, err := loadConfig(os.Getenv, os.LookupEnv); err == nil {
		t.Fatal("empty integer accepted")
	}
}

func TestReviewUnsupportedMethod(t *testing.T) {
	url, _ := failureBench(t)
	req, _ := http.NewRequest("PUT", url+"/foo", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 501 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("status=%d content type=%s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
}
