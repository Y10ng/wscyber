package webapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	coretool "github.com/chainreactors/cyber/core/tool"
)

// 全部为合成数据：本机 httptest 目标与虚构接口路径。

// evidenceCapture 经证据详情 API 读取 capture 元数据对象。
func evidenceCapture(t *testing.T, capability *Capability, taskID, evidenceID string) map[string]any {
	t.Helper()
	mux := http.NewServeMux()
	for _, route := range capability.Routes(nil) {
		mux.Handle(route.Pattern, route.Handler)
	}
	recorder := httptest.NewRecorder()
	mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/webapi/tasks/"+taskID+"/evidence/"+evidenceID, nil))
	var detail struct {
		Capture map[string]any `json:"capture"`
	}
	if recorder.Code != 200 || json.Unmarshal(recorder.Body.Bytes(), &detail) != nil || detail.Capture == nil {
		t.Fatalf("evidence detail = %d %s", recorder.Code, recorder.Body.String())
	}
	return detail.Capture
}

func TestWebAPIHTTPResponseBodyBytesAndContentLength(t *testing.T) {
	large := strings.Repeat("a", 100*1024)
	capability, tool, task, inv, _, _ := newHTTPToolFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/items":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"items":[{"id":1,"name":"演示"}]}`))
		case "/short":
			// 声明 2000、实写 900 后关闭连接：响应体读取中断。
			conn, buffered, err := w.(http.Hijacker).Hijack()
			if err != nil {
				return
			}
			_, _ = buffered.WriteString("HTTP/1.1 200 OK\r\nContent-Type: text/html\r\nContent-Length: 2000\r\n\r\n<html><body>" + strings.Repeat("x", 900-len("<html><body>")))
			_ = buffered.Flush()
			_ = conn.Close()
		case "/chunked":
			w.Header().Set("Content-Type", "text/plain")
			for range 3 {
				_, _ = w.Write([]byte(strings.Repeat("c", 500)))
				w.(http.Flusher).Flush()
			}
		case "/large":
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("Content-Length", strconv.Itoa(len(large)))
			_, _ = w.Write([]byte(large))
		}
	}))

	type want struct {
		status           string
		bodyBytes        float64
		contentLength    any // nil 表示省略
		captureTruncated bool
	}
	cases := []struct {
		path string
		want want
	}{
		{"/api/items", want{requestCompleted, float64(len(`{"items":[{"id":1,"name":"演示"}]}`)), float64(len(`{"items":[{"id":1,"name":"演示"}]}`)), false}},
		// 实际行为：读到 900 字节后 EOF → unexpected EOF，按发送结果未知记录（不重试）；已收到的 900 字节随 Flow 保存。
		{"/short", want{requestUnknown, 900, float64(2000), false}},
		{"/chunked", want{requestCompleted, 1500, nil, false}},
		{"/large", want{requestCompleted, maxCaptureBytes, float64(len(large)), true}},
	}
	for index, c := range cases {
		inv.CallID = "call-size-" + strconv.Itoa(index)
		result, _ := executeHTTP(t, tool, inv, "GET", task.Origins[0]+c.path, "", "")
		var raw map[string]any
		if err := json.Unmarshal([]byte(coretool.ResultText(result)), &raw); err != nil {
			t.Fatal(err)
		}
		if raw["status"] != c.want.status || raw["response_body_bytes"] != c.want.bodyBytes || raw["content_length"] != c.want.contentLength || raw["capture_truncated"] != c.want.captureTruncated {
			t.Fatalf("%s tool result = %v", c.path, raw)
		}
		if _, present := raw["content_length"]; c.want.contentLength == nil && present {
			t.Fatalf("%s content_length should be omitted: %v", c.path, raw)
		}
		capture := evidenceCapture(t, capability, task.ID, raw["evidence_id"].(string))
		if capture["response_body_bytes"] != c.want.bodyBytes || capture["content_length"] != c.want.contentLength || capture["capture_truncated"] != c.want.captureTruncated {
			t.Fatalf("%s evidence capture = %v", c.path, capture)
		}
		if _, present := capture["content_length"]; c.want.contentLength == nil && present {
			t.Fatalf("%s capture content_length should be omitted: %v", c.path, capture)
		}
		switch c.path {
		case "/short":
			if !result.IsError || raw["http_status"] != float64(200) || raw["preview"] != "目标响应未知" {
				t.Fatalf("short response not unknown: %v", raw)
			}
		case "/large":
			if raw["preview_truncated"] != true {
				t.Fatalf("large preview not truncated: %v", raw)
			}
		default:
			if result.IsError || raw["preview_truncated"] != false {
				t.Fatalf("%s preview: %v", c.path, raw)
			}
		}
	}

	// 未发送（范围外）：无响应，两字段都省略。
	inv.CallID = "call-size-denied"
	result, _ := executeHTTP(t, tool, inv, "GET", "https://other.example.test/api/items", "", "")
	var denied map[string]any
	if err := json.Unmarshal([]byte(coretool.ResultText(result)), &denied); err != nil {
		t.Fatal(err)
	}
	if _, present := denied["response_body_bytes"]; present || denied["status"] != "denied" {
		t.Fatalf("unsent result has size: %v", denied)
	}
	if capture := evidenceCapture(t, capability, task.ID, denied["evidence_id"].(string)); capture["response_body_bytes"] != nil || capture["content_length"] != nil {
		t.Fatalf("unsent capture has size: %v", capture)
	}
}
