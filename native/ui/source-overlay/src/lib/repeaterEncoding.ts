// UI-RV2 重放编码：响应按所选编码解码（自动判定），请求在编辑文本与发送字节之间
// 按 UTF-8 / GBK 转换。GBK 没有浏览器原生编码 API，首次需要时用 TextDecoder('gbk')
// 遍历双字节区建立字符→字节反查表（模块内缓存），不引入依赖。

import type { TrafficFlow } from '@cyber/aop'

export type RequestEncoding = 'utf-8' | 'gbk'

export const REQUEST_ENCODINGS: RequestEncoding[] = ['utf-8', 'gbk']

export type ResponseEncoding = 'auto' | 'utf-8' | 'gbk' | 'gb18030' | 'big5' | 'shift_jis' | 'euc-kr' | 'iso-8859-1'

export const RESPONSE_ENCODINGS: ResponseEncoding[] = [
  'auto', 'utf-8', 'gbk', 'gb18030', 'big5', 'shift_jis', 'euc-kr', 'iso-8859-1',
]

/** 下拉显示名（不翻译，编码是固定标签）。 */
export const RESPONSE_ENCODING_NAME: Record<ResponseEncoding, string> = {
  auto: 'Auto',
  'utf-8': 'UTF-8',
  gbk: 'GBK',
  gb18030: 'GB18030',
  big5: 'Big5',
  shift_jis: 'Shift_JIS',
  'euc-kr': 'EUC-KR',
  'iso-8859-1': 'ISO-8859-1',
}

export function bytesToBase64(bytes: Uint8Array): string {
  let binary = ''
  const chunk = 0x8000
  for (let index = 0; index < bytes.length; index += chunk) {
    binary += String.fromCharCode(...bytes.subarray(index, index + chunk))
  }
  return btoa(binary)
}

export function base64ToBytes(value: string): Uint8Array {
  const binary = atob(value)
  const bytes = new Uint8Array(binary.length)
  for (let index = 0; index < binary.length; index += 1) bytes[index] = binary.charCodeAt(index)
  return bytes
}

export function normalizeNewlines(text: string): string {
  return text.replace(/\r\n/g, '\n').replace(/\r/g, '\n')
}

export function decodeBytes(bytes: Uint8Array, encoding: string): string {
  try {
    return new TextDecoder(encoding, { fatal: false }).decode(bytes)
  } catch {
    return new TextDecoder('utf-8', { fatal: false }).decode(bytes)
  }
}

function charsetOfContentType(value: string): string {
  const match = /charset\s*=\s*["']?([\w.:-]+)/i.exec(value)
  return match?.[1] ?? ''
}

const ENCODING_ALIASES: Record<string, ResponseEncoding> = {
  'utf-8': 'utf-8',
  utf8: 'utf-8',
  gbk: 'gbk',
  gb2312: 'gbk',
  'x-gbk': 'gbk',
  gb18030: 'gb18030',
  big5: 'big5',
  'big5-hkscs': 'big5',
  shift_jis: 'shift_jis',
  'shift-jis': 'shift_jis',
  sjis: 'shift_jis',
  'windows-31j': 'shift_jis',
  'euc-kr': 'euc-kr',
  euckr: 'euc-kr',
  'ks_c_5601-1987': 'euc-kr',
  'iso-8859-1': 'iso-8859-1',
  latin1: 'iso-8859-1',
  'windows-1252': 'iso-8859-1',
}

function normalizeEncodingLabel(label: string): ResponseEncoding | null {
  const key = label.trim().toLowerCase()
  return ENCODING_ALIASES[key] ?? null
}

/** 正文前 1KiB 里的 <meta charset> / meta content charset / XML encoding。 */
function sniffMetaCharset(bytes: Uint8Array): ResponseEncoding | null {
  const head = new TextDecoder('iso-8859-1', { fatal: false }).decode(bytes.subarray(0, 1024))
  const xml = /<\?xml[^>]+encoding\s*=\s*["']?([\w.:-]+)/i.exec(head)
  if (xml) {
    const found = normalizeEncodingLabel(xml[1])
    if (found) return found
  }
  // content="text/html; charset=gbk" 也含 charset=，同一正则覆盖。
  const meta = /<meta[^>]*charset\s*=\s*["']?\s*([\w.:-]+)/i.exec(head)
  if (meta) {
    const found = normalizeEncodingLabel(meta[1])
    if (found) return found
  }
  return null
}

function hasUtf8Bom(bytes: Uint8Array): boolean {
  return bytes.length >= 3 && bytes[0] === 0xef && bytes[1] === 0xbb && bytes[2] === 0xbf
}

function isStrictUtf8(bytes: Uint8Array): boolean {
  try {
    new TextDecoder('utf-8', { fatal: true }).decode(bytes)
    return true
  } catch {
    return false
  }
}

/** 自动判定：BOM → Content-Type charset → meta/XML → 严格 UTF-8 → GBK。 */
export function detectResponseEncoding(bytes: Uint8Array, contentType: string): ResponseEncoding {
  if (hasUtf8Bom(bytes)) return 'utf-8'
  const declared = normalizeEncodingLabel(charsetOfContentType(contentType))
  if (declared) return declared
  const sniffed = sniffMetaCharset(bytes)
  if (sniffed) return sniffed
  if (isStrictUtf8(bytes)) return 'utf-8'
  return 'gbk'
}

export function resolveResponseEncoding(
  choice: ResponseEncoding,
  bytes: Uint8Array,
  contentType: string,
): ResponseEncoding {
  return choice === 'auto' ? detectResponseEncoding(bytes, contentType) : choice
}

/** 从证据 Content-Type 自动选请求编码：声明 gbk/gb2312/gb18030 → GBK，否则 UTF-8。 */
export function requestEncodingFromContentType(contentType: string): RequestEncoding {
  const declared = normalizeEncodingLabel(charsetOfContentType(contentType))
  return declared === 'gbk' || declared === 'gb18030' ? 'gbk' : 'utf-8'
}

let gbkReverse: Map<string, number[]> | null = null

/** GBK 双字节区（首 0x81–0xFE、尾 0x40–0xFE 去 0x7F）反查表，首次使用时建立。 */
function gbkReverseMap(): Map<string, number[]> {
  if (gbkReverse) return gbkReverse
  const map = new Map<string, number[]>()
  const decoder = new TextDecoder('gbk', { fatal: false })
  for (let lead = 0x81; lead <= 0xfe; lead += 1) {
    for (let trail = 0x40; trail <= 0xfe; trail += 1) {
      if (trail === 0x7f) continue
      const char = decoder.decode(new Uint8Array([lead, trail]))
      if (char.length === 1 && char !== '�' && !map.has(char)) map.set(char, [lead, trail])
    }
  }
  gbkReverse = map
  return map
}

export interface GbkEncodeFailure {
  /** 1-based 字符位置（按 Unicode 字符计）。 */
  pos: number
  ch: string
}

/** 按 GBK 编码文本；无法编码时返回第一个失败字符（不静默替换）。 */
export function encodeGbk(text: string): { bytes: Uint8Array } | { failure: GbkEncodeFailure } {
  const map = gbkReverseMap()
  const out: number[] = []
  const chars = Array.from(text)
  for (let index = 0; index < chars.length; index += 1) {
    const ch = chars[index]
    const code = ch.codePointAt(0) ?? 0
    if (code <= 0x7f) {
      out.push(code)
      continue
    }
    const pair = map.get(ch)
    if (!pair) return { failure: { pos: index + 1, ch } }
    out.push(pair[0], pair[1])
  }
  return { bytes: new Uint8Array(out) }
}

export function encodeRequestText(
  text: string,
  encoding: RequestEncoding,
): { bytes: Uint8Array } | { failure: GbkEncodeFailure } {
  if (encoding === 'gbk') return encodeGbk(text)
  return { bytes: new TextEncoder().encode(text) }
}

/** 解码原始字节到编辑区文本（统一 LF 显示；未编辑发送仍用原始字节）。 */
export function decodeRequestBytes(bytes: Uint8Array, encoding: RequestEncoding): string {
  return normalizeNewlines(decodeBytes(bytes, encoding))
}

const URL_WITH_SCHEME = /^[a-z][a-z0-9+.-]*:\/\//i

/** 请求行目标：绝对 URL 取 path+search；authority（CONNECT）与非法值原样。 */
function requestTargetOf(url: string): string {
  if (!URL_WITH_SCHEME.test(url)) return url
  try {
    const parsed = new URL(url)
    return `${parsed.pathname}${parsed.search}` || '/'
  } catch {
    return url
  }
}

/** 由证据原始 Flow 重建请求字节：请求行 + 头部（CRLF）+ 空行 + 原始正文字节。 */
export function requestBytesFromFlow(flow: TrafficFlow): Uint8Array {
  const request = flow.request
  if (!request) return new Uint8Array()
  const start = `${request.method} ${requestTargetOf(request.url)} ${request.protocol || 'HTTP/1.1'}`.trim()
  const lines = [start, ...request.headers.map((header) => `${header.name}: ${header.value}`)]
  const head = new TextEncoder().encode(`${lines.join('\r\n')}\r\n\r\n`)
  const body = request.body ?? new Uint8Array()
  const bytes = new Uint8Array(head.length + body.length)
  bytes.set(head, 0)
  bytes.set(body, head.length)
  return bytes
}

/** 从流量/漏洞卡“发送到重放”的标签草稿：保存原始字节与自动选中的编码。 */
export function repeaterDraftFromFlow(flow: TrafficFlow, target: string) {
  const bytes = requestBytesFromFlow(flow)
  const contentType = flow.request?.headers.find((header) => header.name.toLowerCase() === 'content-type')?.value ?? ''
  const encoding = requestEncodingFromContentType(contentType)
  return {
    raw: decodeRequestBytes(bytes, encoding),
    target,
    raw_base64: bytesToBase64(bytes),
    encoding,
    dirty: false,
  }
}
