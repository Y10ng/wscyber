package webapi

import (
	"encoding/json"
	"net/url"
	"regexp"
	"strings"
)

const requestPolicyVersion = "request-signals-v1"

var (
	camelBoundary = regexp.MustCompile(`([a-z0-9])([A-Z])`)
	destructive   = regexp.MustCompile(`(?i)(^|[^a-z])(delete|remove|destroy|drop|truncate|purge|erase|wipe|reset|revoke|shutdown|terminate)([^a-z]|$)|删除|清空|销毁|注销`)
)

// requestReview 仅移植G0明确破坏信号；不宣称覆盖全部业务副作用。人工 Repeater 用它标 destructive；
// 审批判定按两条内置规则分别核对（http.delete_method、http.destructive_signal，见 httpBuiltinHits）。
func requestReview(method, rawURL string, headers map[string]string, body []byte) string {
	if strings.EqualFold(method, "DELETE") {
		return "DELETE 方法"
	}
	return destructiveSignal(rawURL, headers, body)
}

// httpBuiltinHits 是一次 HTTP 请求命中的内置规则（全部列出，停用状态由判定时过滤）。
func httpBuiltinHits(method, rawURL string, headers map[string]string, body []byte) []builtinHit {
	var hits []builtinHit
	if strings.EqualFold(method, "DELETE") {
		hits = append(hits, builtinHit{ID: builtinHTTPDelete})
	}
	if signal := destructiveSignal(rawURL, headers, body); signal != "" {
		hits = append(hits, builtinHit{ID: builtinHTTPSignal, Detail: signal})
	}
	return hits
}

// destructiveSignal：路径/查询/方法覆盖头/正文（含 JSON 键值）的破坏性关键词信号；空串为无。
func destructiveSignal(rawURL string, headers map[string]string, body []byte) string {
	u, err := url.Parse(rawURL)
	if err != nil || dangerousText(u.EscapedPath()) || dangerousText(u.RawQuery) {
		return "路径或查询包含破坏性操作信号"
	}
	for key, value := range headers {
		switch strings.ToLower(key) {
		case "x-http-method-override", "x-method-override", "x-http-method":
			if dangerousText(value) {
				return "方法覆盖头包含破坏性操作信号"
			}
		}
	}
	if dangerousText(string(body)) {
		return "正文包含破坏性操作信号"
	}
	var decoded any
	if json.Unmarshal(body, &decoded) == nil && dangerousJSON(decoded) {
		return "JSON 正文包含破坏性操作信号"
	}
	return ""
}

func dangerousText(value string) bool {
	for i := 0; i < 3; i++ {
		if destructive.MatchString(camelBoundary.ReplaceAllString(value, "$1 $2")) {
			return true
		}
		decoded, err := url.QueryUnescape(value)
		if err != nil || decoded == value {
			break
		}
		value = decoded
	}
	return false
}

func dangerousJSON(value any) bool {
	switch v := value.(type) {
	case string:
		return dangerousText(v)
	case []any:
		for _, item := range v {
			if dangerousJSON(item) {
				return true
			}
		}
	case map[string]any:
		for key, item := range v {
			if dangerousText(key) || dangerousJSON(item) {
				return true
			}
		}
	}
	return false
}
