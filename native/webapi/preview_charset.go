package webapi

import (
	"bytes"
	"errors"
	"mime"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/chainreactors/cyber/aop/traffic"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/htmlindex"
	"golang.org/x/text/encoding/unicode"
	"golang.org/x/text/transform"
	"google.golang.org/protobuf/proto"
)

// 非 UTF-8 文本预览转码（B-R4）：只影响给模型/证据详情看的预览；存证原始字节、截断标记、Flow 原文不变。
// 判定顺序：BOM → Content-Type 的 charset= → 正文前 1KiB 的 HTML <meta charset>/XML encoding= →
// 无声明且非 UTF-8 时按 previewFallbackCharsets 依次试，首个无替换字符（且无控制字符）的结果胜出。

const previewSniffBytes = 1024

// previewFallbackCharsets 是无声明时的常见旧式字符集回退顺序。
var previewFallbackCharsets = []string{"gbk", "gb18030", "big5", "shift_jis", "euc-kr", "windows-1252"}

var (
	metaCharsetPattern = regexp.MustCompile(`(?i)<meta[^>]*?charset\s*=\s*["']?\s*([a-z0-9_.:\-]+)`)
	xmlEncodingPattern = regexp.MustCompile(`(?i)<\?xml[^>]*?encoding\s*=\s*["']([a-z0-9_.:\-]+)["']`)
)

// textualContentType：文本类 content-type（或缺省）才尝试按文本预览；图片、压缩包等仍 base64。
func textualContentType(contentType string) bool {
	lower := strings.ToLower(strings.TrimSpace(contentType))
	if lower == "" {
		return true
	}
	media := lower
	if index := strings.IndexByte(media, ';'); index >= 0 {
		media = strings.TrimSpace(media[:index])
	}
	return strings.HasPrefix(media, "text/") || strings.Contains(media, "json") || strings.Contains(media, "xml") ||
		strings.Contains(media, "javascript") || strings.Contains(media, "ecmascript") || media == "application/x-www-form-urlencoded"
}

// declaredCharset 返回 Content-Type 的 charset= 参数（小写，未声明为空）。
func declaredCharset(contentType string) string {
	if contentType == "" {
		return ""
	}
	if _, params, err := mime.ParseMediaType(contentType); err == nil {
		return strings.ToLower(strings.TrimSpace(params["charset"]))
	}
	// 不规范的头（如重复参数）按字面找 charset=。
	lower := strings.ToLower(contentType)
	if index := strings.Index(lower, "charset="); index >= 0 {
		value := strings.Trim(strings.TrimSpace(lower[index+len("charset="):]), `"'`)
		if end := strings.IndexAny(value, `;, "'`); end >= 0 {
			value = value[:end]
		}
		return value
	}
	return ""
}

// sniffDocumentCharset 只看正文前 1KiB 的 <meta charset> 或 XML 声明 encoding=。
func sniffDocumentCharset(body []byte) string {
	head := body
	if len(head) > previewSniffBytes {
		head = head[:previewSniffBytes]
	}
	if match := metaCharsetPattern.FindSubmatch(head); match != nil {
		return strings.ToLower(string(match[1]))
	}
	if match := xmlEncodingPattern.FindSubmatch(head); match != nil {
		return strings.ToLower(string(match[1]))
	}
	return ""
}

func isUTF8Label(label string) bool {
	return label == "utf-8" || label == "utf8" || label == "unicode-1-1-utf-8"
}

// textPreviewSource 是判定结果：text 为 UTF-8 文本，charset 非空表示经转码（用于 preview_charset 标记），
// trimmed 为因截断而去掉的末尾残缺字符字节数。ok=false 表示应按二进制 base64 预览。
type textPreviewSource struct {
	text    []byte
	charset string
	trimmed int
	ok      bool
}

// decodeTextPreview 按声明/嗅探/回退把文本类响应转成 UTF-8；cut 表示 captured 已被截断（末尾可能是残缺字符）。
func decodeTextPreview(captured []byte, contentType string, cut bool) textPreviewSource {
	if !textualContentType(contentType) {
		return textPreviewSource{}
	}
	// BOM 优先（WHATWG 同序）：UTF-8 BOM 按 UTF-8 原样；UTF-16 BOM 去掉后按对应字节序转码。
	switch {
	case bytes.HasPrefix(captured, []byte{0xEF, 0xBB, 0xBF}):
		return utf8Preview(captured, cut)
	case bytes.HasPrefix(captured, []byte{0xFF, 0xFE}):
		return decodeWith(captured[2:], unicode.UTF16(unicode.LittleEndian, unicode.IgnoreBOM), "utf-16le", cut, false)
	case bytes.HasPrefix(captured, []byte{0xFE, 0xFF}):
		return decodeWith(captured[2:], unicode.UTF16(unicode.BigEndian, unicode.IgnoreBOM), "utf-16be", cut, false)
	}
	label := declaredCharset(contentType)
	if label == "" {
		label = sniffDocumentCharset(captured)
	}
	if label != "" && !isUTF8Label(label) {
		if enc, err := htmlindex.Get(label); err == nil {
			name, _ := htmlindex.Name(enc)
			if isUTF8Label(name) {
				label = "utf-8"
			} else if result := decodeWith(captured, enc, name, cut, false); result.ok {
				return result
			}
		}
	}
	if result := utf8Preview(captured, cut); result.ok {
		return result
	}
	for _, candidate := range previewFallbackCharsets {
		enc, err := htmlindex.Get(candidate)
		if err != nil {
			continue
		}
		name, _ := htmlindex.Name(enc)
		if result := decodeWith(captured, enc, name, cut, true); result.ok {
			return result
		}
	}
	return textPreviewSource{}
}

func utf8Preview(captured []byte, cut bool) textPreviewSource {
	trimmed := 0
	if cut || len(captured) >= maxPreviewBytes {
		captured, trimmed = trimIncompleteUTF8Tail(captured)
	}
	if !utf8.Valid(captured) {
		return textPreviewSource{}
	}
	return textPreviewSource{text: captured, trimmed: trimmed, ok: true}
}

// decodeWith 用 enc 解码。cut（已截断）时按流式语义解码：末尾不完整的多字节序列不算错误、照实计入 trimmed，
// 非法字节仍出替换字符。结果含控制字符（制表/换行/回车/换页除外）即视为二进制；strict（无声明的回退）时还不得含替换字符。
func decodeWith(captured []byte, enc encoding.Encoding, name string, cut, strict bool) textPreviewSource {
	atEOF := !(cut || len(captured) >= maxPreviewBytes)
	dst := make([]byte, 4*len(captured)+16) // 任一受支持字符集每源字节至多产出 3 字节 UTF-8（UTF-16 两字节至多 4 字节）
	nDst, nSrc, err := enc.NewDecoder().Transform(dst, captured, atEOF)
	if err != nil && !(errors.Is(err, transform.ErrShortSrc) && !atEOF) {
		return textPreviewSource{}
	}
	decoded := dst[:nDst]
	if strict && bytes.ContainsRune(decoded, utf8.RuneError) || hasBinaryControl(decoded) {
		return textPreviewSource{}
	}
	if !utf8.Valid(decoded) {
		return textPreviewSource{}
	}
	if bytes.Equal(decoded, captured[:nSrc]) {
		name = "" // 纯 ASCII 等转码前后逐字节相同：不算转码，不标 preview_charset
	}
	return textPreviewSource{text: decoded, charset: name, trimmed: len(captured) - nSrc, ok: true}
}

func hasBinaryControl(text []byte) bool {
	for _, r := range string(text) {
		if r < 0x20 && r != '\t' && r != '\n' && r != '\r' && r != '\f' || r >= 0x7f && r <= 0x9f {
			return true
		}
	}
	return false
}

// evidencePreviewCharset 由存证 Flow（响应 Content-Type 与已保存正文）现算预览是否经转码及其字符集名，不另存列：
// 按写入时同一判定重算预览，只有与已保存预览逐字节相同时才给出（unknown 等占位预览、base64 预览不会误标）。
func evidencePreviewCharset(flowPB []byte, preview []byte, captureTruncated bool) string {
	if len(flowPB) == 0 || len(preview) == 0 || bytes.HasPrefix(preview, []byte("base64:")) {
		return ""
	}
	var flow traffic.Flow
	if proto.Unmarshal(flowPB, &flow) != nil || flow.GetResponse() == nil {
		return ""
	}
	contentType := ""
	for _, header := range flow.GetResponse().GetHeaders() {
		if strings.EqualFold(header.GetName(), "Content-Type") {
			contentType = header.GetValue()
			break
		}
	}
	again, _, charset := responsePreviewCharset(flow.GetResponse().GetBody(), contentType, captureTruncated)
	if charset == "" || !bytes.Equal(again, preview) {
		return ""
	}
	return charset
}
