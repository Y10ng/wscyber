package webapi

import (
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/chainreactors/cyber/core/operation"
	coretool "github.com/chainreactors/cyber/core/tool"
)

// PX1b：路径 A 对自签/过期/主机名不符的 HTTPS 目标照常发送并在证据上标注（生产 directTLS：系统根、不注入合成根）。

func selfSignedLeaf(t *testing.T, cn string, ips []net.IP, dns []string, expired bool) *synthCA {
	t.Helper()
	tmpl := &x509.Certificate{Subject: pkix.Name{CommonName: cn}, IPAddresses: ips, DNSNames: dns,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, KeyUsage: x509.KeyUsageDigitalSignature}
	if expired {
		tmpl.NotBefore, tmpl.NotAfter = time.Now().Add(-48*time.Hour), time.Now().Add(-24*time.Hour)
	}
	return synthIssue(t, nil, tmpl) // 无 AIA：不会触发补链出网
}

func TestWebAPIHTTPSelfSignedContinuesWithWarning(t *testing.T) {
	database := newTestHub(t)
	capability, err := NewCapability(database.URL, database.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = capability.Close(t.Context()) })
	mux := http.NewServeMux()
	for _, route := range capability.Routes(nil) {
		mux.Handle(route.Pattern, route.Handler)
	}
	tool := &httpTool{store: capability.store, secrets: capability.secrets}
	loopback := []net.IP{net.ParseIP("127.0.0.1")}
	cases := []struct {
		name, category string
		leaf           *synthCA
	}{
		{"self_signed", tlsWarnUnknownAuthority, selfSignedLeaf(t, proxyTestDomain, loopback, nil, false)},
		{"expired", tlsWarnExpired, selfSignedLeaf(t, proxyTestDomain, loopback, nil, true)},
		{"hostname_mismatch", tlsWarnHostnameMismatch, selfSignedLeaf(t, "other.example.test", nil, []string{"other.example.test"}, false)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			addr := startLeafOnlyServer(t, tc.leaf.key, tc.leaf.cert)
			outcome, err := capability.store.Save(t.Context(), "task-tlsw-"+tc.name, "合成", "证书放宽", []string{"https://" + addr})
			if err != nil {
				t.Fatal(err)
			}
			task := outcome.Task
			inv := operation.Invocation{SessionID: task.InitialSessionID, TurnID: "turn-1", CallID: "call-" + tc.name}
			result, item := executeHTTP(t, tool, inv, "GET", "https://"+addr+"/api/health", "", "")
			text := coretool.ResultText(result)
			if result.IsError || item.Status != requestCompleted || item.HTTPStatus != 200 || item.Preview != "ok" {
				t.Fatalf("%s 应照常完成：%+v / %s", tc.name, item, text)
			}
			if !strings.HasPrefix(text, "注意：目标证书未通过校验（"+tlsWarningLabels[tc.category]+"），已按不校验继续发送\n{") {
				t.Fatalf("工具结果首行提示 %q", text)
			}
			// 证据列表与详情返回 tls_warning。
			var list struct {
				Items []Evidence `json:"items"`
			}
			recorder := httptest.NewRecorder()
			mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/webapi/tasks/"+task.ID+"/evidence", nil))
			if err := json.Unmarshal(recorder.Body.Bytes(), &list); err != nil || recorder.Code != 200 || len(list.Items) != 1 {
				t.Fatalf("证据列表 %d %s", recorder.Code, recorder.Body.String())
			}
			warning := list.Items[0].TLSWarning
			if warning == nil || warning.Category != tc.category || !strings.Contains(warning.Subject, "CN=") || warning.Issuer != warning.Subject || warning.NotAfter != tc.leaf.cert.NotAfter.UTC().Format(time.RFC3339) {
				t.Fatalf("列表 tls_warning %+v", warning)
			}
			recorder = httptest.NewRecorder()
			mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/webapi/tasks/"+task.ID+"/evidence/"+item.EvidenceID, nil))
			var detail map[string]any
			if err := json.Unmarshal(recorder.Body.Bytes(), &detail); err != nil || recorder.Code != 200 {
				t.Fatalf("证据详情 %d %s", recorder.Code, recorder.Body.String())
			}
			top, _ := detail["tls_warning"].(map[string]any)
			meta, _ := detail["metadata"].(map[string]any)
			nested, _ := meta["tls_warning"].(map[string]any)
			if top["category"] != tc.category || nested["category"] != tc.category {
				t.Fatalf("详情 tls_warning %v / %v", detail["tls_warning"], meta["tls_warning"])
			}
		})
	}
	// 明文 HTTP 与无问题的证据：tls_warning 为 null（字段存在）。
	plain := newStandInTarget(t, "plain")
	outcome, err := capability.store.Save(t.Context(), "task-tlsw-plain", "合成", "明文", []string{"http://" + plain.addrPort})
	if err != nil {
		t.Fatal(err)
	}
	_, item := executeHTTP(t, tool, operation.Invocation{SessionID: outcome.Task.InitialSessionID, TurnID: "turn-1", CallID: "call-plain"}, "GET", "http://"+plain.addrPort+"/", "", "")
	recorder := httptest.NewRecorder()
	mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/webapi/tasks/"+outcome.Task.ID+"/evidence/"+item.EvidenceID, nil))
	if !strings.Contains(recorder.Body.String(), `"tls_warning":null`) {
		t.Fatalf("无问题证据应 tls_warning=null：%s", recorder.Body.String())
	}
}

func TestTLSWarningCategoryAndSummaryBounded(t *testing.T) {
	leaf := selfSignedLeaf(t, strings.Repeat("长", 500), nil, nil, false)
	warning := newTLSWarning(x509.UnknownAuthorityError{}, []*x509.Certificate{leaf.cert})
	if warning.Category != tlsWarnUnknownAuthority || len([]rune(warning.Subject)) > tlsWarningSummaryRunes || len([]rune(warning.Issuer)) > tlsWarningSummaryRunes {
		t.Fatalf("warning %+v", warning)
	}
	for _, tc := range []struct {
		err  error
		want string
	}{
		{x509.HostnameError{Certificate: leaf.cert, Host: "x.example.test"}, tlsWarnHostnameMismatch},
		{x509.CertificateInvalidError{Cert: leaf.cert, Reason: x509.Expired}, tlsWarnExpired},
		{x509.CertificateInvalidError{Cert: leaf.cert, Reason: x509.IncompatibleUsage}, tlsWarnOther},
		{&tlsChainIncompleteError{}, tlsWarnUnknownAuthority},
	} {
		if got := tlsWarningCategory(tc.err); got != tc.want {
			t.Errorf("%T = %s, want %s", tc.err, got, tc.want)
		}
	}
}

func TestAuthzCompareResultsTLSWarningNote(t *testing.T) {
	plain := formatAuthzCompareResults("we-1", []AuthzCompareVariant{{Label: "b", Status: "sent"}})
	if strings.HasPrefix(plain, "注意：") {
		t.Fatalf("无标注不应提示：%s", plain)
	}
	warned := formatAuthzCompareResults("we-1", []AuthzCompareVariant{{Label: "b", Status: "sent", TLSWarning: &TLSWarning{Category: tlsWarnExpired}}})
	if !strings.HasPrefix(warned, tlsWarningNote(tlsWarnExpired)+"\n原请求证据：we-1") {
		t.Fatalf("越权对比结果首行提示：%s", warned)
	}
}
