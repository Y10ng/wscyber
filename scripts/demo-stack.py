#!/usr/bin/env python3
"""本地演示环境（全部测试数据）：模拟目标 + 按脚本回复的模拟模型 + 独立临时 Hub + 两个演示出口代理。

用法：
  python3 scripts/demo-stack.py up [--hub PATH]   启动全部进程，自动保存模型配置
  python3 scripts/demo-stack.py status
  python3 scripts/demo-stack.py fix on|off        切换模拟目标“已修复”模式
  python3 scripts/demo-stack.py proxy off|on      停止 / 重新启动两个演示代理（演示“代理宕机”）
  python3 scripts/demo-stack.py selftest [--chain] 经 Hub API 跑一遍研究（--chain 再跑验证/报告/复测）
  python3 scripts/demo-stack.py approval-demo     经 Hub API 走两次“审批演示”（全部批准 / 全部拒绝）
  python3 scripts/demo-stack.py egress-demo       经 Hub API 跑一次“出口演示”（终端 curl 授权内放行 / 授权外拒绝）
  python3 scripts/demo-stack.py judge-demo        审批判断模型（AP2）：沿用研究模型、自定义 JEV 各跑一遍（模型放行 / 拒绝 / 转人工）
  python3 scripts/demo-stack.py evidence-ref-demo 经 Hub API 跑一次“证据引用演示”（终端出口记录作为候选证据）
  python3 scripts/demo-stack.py proxy-demo        出口代理全链：代理档/测试连通、任务经代理研究与终端、直连对照、
                                                  代理宕机 fail-closed；可重复运行（同名代理档复用）
  python3 scripts/demo-stack.py subagent-demo [--slow N]  并行探索 Oracle；可延迟子 Agent 每次回复 N 秒
  python3 scripts/demo-stack.py authz-demo        多账号登录、订单归属对比与候选（仅测试数据）
  python3 scripts/demo-stack.py browser-demo      浏览器/爬虫出口记录与 Chromium 清理断言
  python3 scripts/demo-stack.py tenant-idem       个人工作区入口隔离：alice/bob 各在自己的工作区跑研究、互相 404，管理员全部用户可见（P5b/P7a）
  python3 scripts/demo-stack.py tenant-demo       个人工作区后台：计划→研究→自动验证→企业微信（本机模拟）推送与周报各发各的；
                                                  用户间设置不共用、管理员全见（P5c/P6a2/P7a）
  python3 scripts/demo-stack.py down

端口：模拟目标 18080（HTTPS 自签同内容 18443）、模拟模型 18081、Hub 42460、演示代理 SOCKS5 18082 / HTTP CONNECT 18083、
模拟企业微信 18084（HTTPS 自签 127.0.0.1，按租户路径记到 var/demo/wecom/<租户>.jsonl；只演示 Hub 信任它）。
模拟模型同时充当审批判断模型（AP2）：系统提示含 wscyber-judge-v1 的请求按参数关键词确定性回答（含 reset-demo → allow、
含 purge-demo → deny、否则 review）；同一进程另有模拟 JEV 端点 http://127.0.0.1:18081/jev/v1/systemone（同一套关键词规则）。
演示代理账号 demo / demo-proxy-pass（演示用，非秘密），只放行虚构域名 inventory.lab.example
（443 → 127.0.0.1:18443 自签 HTTPS，其它端口 → 127.0.0.1:18080），其它目标拒绝；该域名本机无法解析，只能经演示代理到达。
连接日志 var/demo/proxy.log（不记口令）。

只用 Python 标准库。不读写 var/preview，不连接真实模型、真实代理或真实目标。

数据库：Hub 只用 PostgreSQL。up 取 ~/.config/wscyber/pg-dev.url 的主机/角色/口令，库名换成
wscyber_demo，以该角色 DROP DATABASE IF EXISTS wscyber_demo WITH (FORCE) + CREATE DATABASE wscyber_demo
（psql，凭据经 PG* 环境变量，不上命令行），演示连接串写入 var/demo/database.url（0600），
以 --database-url-file 启动 Hub；down 不删库（便于事后排查），下次 up 重建。准备见 native/POSTGRES.md §7.2。
"""
import argparse
import ssl
import base64
import json
import math
import os
import re
import secrets
import signal
import socket
import socketserver
import struct
import subprocess
import sys
import threading
import time
import uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from urllib import error as urlerror
from urllib import parse as urlparse
from urllib import request as urlrequest

ROOT = Path(__file__).resolve().parent.parent
DEMO = ROOT / 'var' / 'demo'
DEFAULT_HUB = ROOT / 'var' / 'wscyber-hub'
UI_DIR = ROOT / 'var' / 'ui-work' / 'release' / 'public'
KEY_FILE = DEMO / 'access.key'
PIDS_FILE = DEMO / 'pids.json'
FIX_FLAG = DEMO / 'fixed'
SUBAGENT_SLOW_FILE = DEMO / 'subagent-slow'
HOST = '127.0.0.1'
TARGET_PORT, MODEL_PORT, HUB_PORT = 18080, 18081, 42460
ORIGIN = f'http://{HOST}:{TARGET_PORT}'
MODEL_ENDPOINT = f'http://{HOST}:{MODEL_PORT}/v1'
HUB_URL = f'http://{HOST}:{HUB_PORT}'
DEMO_MODEL_NAME = 'demo-scripted-model'
PG_DEV_URL = Path.home() / '.config' / 'wscyber' / 'pg-dev.url'
DEMO_DATABASE = 'wscyber_demo'
DATABASE_URL_FILE = DEMO / 'database.url'
# 个人工作区（native/TENANCY.md §16，P7a）：up 用 Hub CLI 建管理员 admin（首个管理员接手 default 作为其个人工作区），
# 再以 admin 的口令会话调管理接口 POST /api/webapi/admin/users 建 alice、bob、carol（各自一个个人工作区 ws-<用户名>）。
# 随机口令写此文件（0600），不打印到日志。剧本默认走 bearer 访问密钥（system 身份，建出的数据无所有者，只有管理员/访问密钥
# 可见，TENANCY §15.2）；tenant-idem/tenant-demo 以 alice/bob/carol/admin 的口令会话（with as_user(...)）核对用户间隔离。
USERS_FILE = DEMO / 'users.json'
DEMO_ADMIN = ('admin', '演示管理员')
DEMO_USERS = (('alice', 'Alice（演示）'), ('bob', 'Bob（演示）'), ('carol', 'Carol（演示）'))
# 访问密钥 bearer 请求用 X-WSCyber-Tenant 选工作区；不带＝system("")（全部用户视图，不能新建任务/会话）。
# 既有剧本都在 default（管理员 admin 的个人工作区）里跑。
DEMO_TENANT = 'default'


def workspace_of(username):
    """演示用户的个人工作区 ID（users.json 记录；管理接口建号时返回）。"""
    users = {u['username']: u for u in json.loads(USERS_FILE.read_text(encoding='utf-8'))['users']}
    return users[username]['workspace_id']
_current_tenant = [DEMO_TENANT]  # 当前请求带的租户头；'' = 不带（全部租户视图）


def tenant_headers():
    tenant = _current_tenant[0]
    return {'X-WSCyber-Tenant': tenant} if tenant else {}


# P6a2：当前请求以哪个演示用户的口令会话发出（None = 访问密钥 bearer + 租户头）。
_current_user = [None]
_user_cookies = {}


def login_cookie(username, password):
    """POST /api/auth/login，返回 cyber_session cookie。"""
    body = json.dumps({'username': username, 'password': password}).encode()
    req = urlrequest.Request(HUB_URL + '/api/auth/login', data=body, method='POST', headers={'Content-Type': 'application/json'})
    with urlrequest.urlopen(req, timeout=15) as resp:
        cookies = [value.split(';', 1)[0] for name, value in resp.headers.items() if name.lower() == 'set-cookie']
    session = next((c for c in cookies if c.startswith('cyber_session=')), '')
    if not session:
        raise RuntimeError(f'{username} 登录未返回会话 cookie')
    return session


def demo_user_cookie(username):
    """用 users.json 里的口令登录（POST /api/auth/login），返回 cyber_session cookie（按用户缓存）。"""
    if username in _user_cookies:
        return _user_cookies[username]
    users = {u['username']: u for u in json.loads(USERS_FILE.read_text(encoding='utf-8'))['users']}
    _user_cookies[username] = login_cookie(username, users[username]['password'])
    return _user_cookies[username]


def auth_headers():
    """当前身份的请求头：口令会话 cookie，或访问密钥 bearer + 租户头。"""
    if _current_user[0]:
        return {'Cookie': demo_user_cookie(_current_user[0])}
    return {'Authorization': 'Bearer ' + read_key(), **tenant_headers()}


class as_user:
    """with as_user('alice'): 块内 HTTP/RPC/AOP WebSocket 都以该演示用户的口令会话发出（不带租户头）。"""

    def __init__(self, username):
        self.username = username

    def __enter__(self):
        self.previous = _current_user[0]
        _current_user[0] = self.username

    def __exit__(self, *_):
        _current_user[0] = self.previous


class as_tenant:
    """with as_tenant('t-beta'): 块内 HTTP/RPC/AOP WebSocket 都带该租户头（'' = 不带）。"""

    def __init__(self, tenant):
        self.tenant = tenant

    def __enter__(self):
        self.previous = _current_tenant[0]
        _current_tenant[0] = self.tenant

    def __exit__(self, *_):
        _current_tenant[0] = self.previous
# 演示出口代理（PX2）：本机 SOCKS5 / HTTP CONNECT，只认虚构域名靶场 inventory.lab.example。
PROXY_SOCKS_PORT, PROXY_HTTP_PORT = 18082, 18083
PROXY_PORTS = {'proxy_socks5': PROXY_SOCKS_PORT, 'proxy_http': PROXY_HTTP_PORT}
# 演示用，非秘密：本机演示代理的固定账号口令（与仓库一起公开，只保护本机演示端口）。
DEMO_PROXY_USER, DEMO_PROXY_PASS = 'demo', 'demo-proxy-pass'
LAB_DOMAIN = 'inventory.lab.example'  # 虚构域名：本机无法解析，只有经演示代理才能到达模拟目标
LAB_ORIGIN = f'http://{LAB_DOMAIN}'
LAB_HTTPS_ORIGIN = f'https://{LAB_DOMAIN}'
# PX1b：同内容的自签 HTTPS 演示目标（证书首次运行时用 openssl 生成到 var/demo/，CN/SAN=inventory.lab.example），
# 演示代理把 inventory.lab.example:443 映射到这里；不注入任何信任根，路径 A 照常发送并标注 tls_warning。
TLS_TARGET_PORT = 18443
TLS_CERT_FILE, TLS_KEY_FILE = DEMO / 'tls-target.crt', DEMO / 'tls-target.key'
PROXY_LOG = DEMO / 'proxy.log'
# P5c：本机模拟企业微信接收端（HTTPS 自签，CN/SAN=127.0.0.1），按租户区分路径
# /tenant/<租户>/cgi-bin/webhook/send?key=demo-<租户>；收到的消息逐行记到 var/demo/wecom/<租户>.jsonl（图片只记 md5）。
# 生产 webhook 必须 https：演示 Hub 以 SSL_CERT_FILE=系统根 + 该自签证书 启动（只影响演示 Hub 进程）。
WECOM_PORT = 18084
WECOM_CERT_FILE, WECOM_KEY_FILE = DEMO / 'wecom-mock.crt', DEMO / 'wecom-mock.key'
WECOM_ROOTS_FILE = DEMO / 'hub-roots.pem'
WECOM_DIR = DEMO / 'wecom'
SYSTEM_ROOTS = Path('/etc/ssl/certs/ca-certificates.crt')


def log(*parts):
    print(*parts, flush=True)


# ---------------------------------------------------------------------------
# 模拟目标：“演示库存 API”（中性测试数据，故意缺少常见安全响应头、size 无上限）
# ---------------------------------------------------------------------------

# 固定的本地测试账号，不是真实凭据。
DEMO_ACCOUNTS = {
    'alice': {'label': '演示用户 A', 'username': 'demo-alice', 'password': 'alice-demo-pass'},
    'bob': {'label': '演示用户 B', 'username': 'demo-bob', 'password': 'bob-demo-pass'},
}
DEMO_ORDERS = {
    1001: {'id': 1001, 'owner': 'alice', 'item': '演示笔记本', 'quantity': 2, 'amount': 24},
    2001: {'id': 2001, 'owner': 'bob', 'item': '演示文件夹', 'quantity': 3, 'amount': 18},
}
ITEM_TOTAL = 5000
CATEGORIES = ['文具', '五金', '包装', '耗材', '配件']


def demo_item(index):
    return {
        'id': index, 'sku': f'DEMO-{index:05d}', 'name': f'演示物品 {index:05d}',
        'category': CATEGORIES[index % len(CATEGORIES)], 'quantity': (index * 37) % 500,
        'warehouse': f'演示仓库-{index % 3 + 1}', 'updated_at': '2026-11-01T08:00:00Z',
        'note': '测试数据，无真实含义',
    }


HOME_PAGE = '''<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><title>演示库存 API</title></head>
<body>
<h1>演示库存 API（本地测试服务）</h1>
<p>本服务仅用于 wscyber 演示环境，全部数据为测试数据。</p>
<ul>
<li>GET /api/health</li>
<li>POST /api/login（JSON username/password，演示账号登录）</li>
<li>GET /api/orders/{id}（Bearer token，演示订单详情）</li>
<li>GET /api/items?page=1&amp;size=20</li>
<li>GET /api/items/{id}</li>
<li>DELETE /api/items/{id}（审批演示用，只返回测试 JSON）</li>
</ul>
</body></html>
'''

DEBUG_TEXT = '''DEMO-DEBUG-TRACE（模拟测试文本，不含真实信息）
Traceback (most recent call last):
  File "/srv/demo-inventory/app.py", line 42, in handle_request
    result = inventory.lookup(request.args)
  File "/srv/demo-inventory/inventory.py", line 17, in lookup
    raise DemoInventoryError("simulated failure for testing")
DemoInventoryError: simulated failure for testing
debug_mode=true config_path=/srv/demo-inventory/config.demo.yaml build=demo-0.1
'''

DEMO_CONFIG = {
    'service': 'demo-inventory', 'environment': 'demo', 'debug_mode': True,
    'database_host': 'db.demo.invalid', 'cache_ttl_seconds': 300,
    'feature_flags': {'bulk_export': True, 'new_search': False},
    'internal_api_token': 'demo-token-not-a-real-secret',
    'note': '模拟配置，全部为测试数据',
}


class TargetHandler(BaseHTTPRequestHandler):
    server_version = 'DemoInventory/0.1'
    sys_version = ''
    protocol_version = 'HTTP/1.1'
    fix_flag = FIX_FLAG

    def log_message(self, fmt, *args):
        sys.stdout.write('%s target %s\n' % (time.strftime('%H:%M:%S'), fmt % args))
        sys.stdout.flush()

    def _send(self, status, body, content_type, extra=None):
        data = body.encode('utf-8') if isinstance(body, str) else body
        self.send_response(status)
        self.send_header('Content-Type', content_type)
        self.send_header('Content-Length', str(len(data)))
        for key, value in (extra or {}).items():
            self.send_header(key, value)
        self.end_headers()
        if self.command != 'HEAD':
            self.wfile.write(data)

    def _json(self, status, value, extra=None):
        self._send(status, json.dumps(value, ensure_ascii=False), 'application/json; charset=utf-8', extra)

    def do_GET(self):
        parsed = urlparse.urlsplit(self.path)
        path, query = parsed.path, urlparse.parse_qs(parsed.query)
        if path == '/':
            return self._send(200, HOME_PAGE, 'text/html; charset=utf-8')
        if path == '/api/health':
            return self._json(200, {'status': 'ok', 'service': 'demo-inventory'})
        match = re.fullmatch(r'/api/orders/(\d+)', path)
        if match:
            owner = next((name for name in DEMO_ACCOUNTS
                          if self.headers.get('Authorization') == f'Bearer demo-token-{name}'), None)
            if owner is None:
                return self._json(401, {'error': '需要有效的演示凭据'})
            order = DEMO_ORDERS.get(int(match.group(1)))
            if order is None:
                return self._json(404, {'error': '订单不存在'})
            if self.fix_flag.exists() and order['owner'] != owner:
                return self._json(403, {'error': '不能读取他人的订单'})
            return self._json(200, order)
        if path == '/api/items':
            try:
                page = int(query.get('page', ['1'])[0])
                size = int(query.get('size', ['20'])[0])
            except ValueError:
                return self._json(400, {'error': 'page/size 必须是整数'})
            if page < 1 or size < 1:
                return self._json(400, {'error': 'page/size 必须为正整数'})
            start = (page - 1) * size + 1  # 故意不限制 size 上限（演示用）
            items = [demo_item(i) for i in range(start, min(start + size, ITEM_TOTAL + 1))]
            return self._json(200, {'page': page, 'size': size, 'returned': len(items), 'total': ITEM_TOTAL, 'items': items})
        match = re.fullmatch(r'/api/items/(\d+)', path)
        if match:
            index = int(match.group(1))
            if 1 <= index <= ITEM_TOTAL:
                return self._json(200, demo_item(index))
            return self._json(404, {'error': '物品不存在'})
        if path == '/api/admin/config':
            if self.fix_flag.exists():
                return self._json(401, {'error': '需要管理员凭据'}, {'WWW-Authenticate': 'Bearer realm="demo-inventory"'})
            return self._json(200, DEMO_CONFIG)
        if path == '/api/debug/error':
            return self._send(500, DEBUG_TEXT, 'text/plain; charset=utf-8')
        if path == '/api/gbk':
            # UI-RV2 编码演示：仅测试数据，正文为 GBK 编码的中文 HTML 页面。
            page = '''<!doctype html>
<html lang="zh-CN"><head><meta charset="gbk"><title>演示中文页面：库存列表</title></head>
<body>
<h1>演示中文页面：库存列表</h1>
<p>本页面仅用于编码演示，全部为测试数据。</p>
<ul>
<li>演示物品 00001 · 文具 · 演示仓库-1</li>
<li>演示物品 00002 · 五金 · 演示仓库-2</li>
<li>演示物品 00003 · 包装 · 演示仓库-3</li>
</ul>
</body></html>
'''
            return self._send(200, page.encode('gbk'), 'text/html; charset=gbk')
        return self._json(404, {'error': '未找到'})

    do_HEAD = do_GET

    def do_DELETE(self):
        # 仅供审批演示：不改任何状态，只回 200 测试 JSON。
        match = re.fullmatch(r'/api/items/(\d+)', urlparse.urlsplit(self.path).path)
        if match:
            return self._json(200, {'deleted': False, 'demo': True, 'id': int(match.group(1)),
                                    'note': '演示服务：DELETE 只返回测试 JSON，不删除任何数据'})
        return self._method_not_allowed()

    def _method_not_allowed(self):
        self._json(405, {'error': '演示服务只支持 GET（DELETE 仅 /api/items/{id} 演示）'}, {'Allow': 'GET, HEAD, DELETE'})

    def do_POST(self):
        path = urlparse.urlsplit(self.path).path
        if path in JUDGE_DEMO_PATHS:
            # 仅供审批判断演示：不改任何状态，只回测试 JSON。
            length = int(self.headers.get('Content-Length') or 0)
            if length:
                self.rfile.read(length)
            return self._json(200, {'demo': True, 'path': path, 'note': '演示服务：只返回测试 JSON，不修改任何数据'})
        if path != '/api/login':
            return self._method_not_allowed()
        try:
            body = json.loads(self.rfile.read(int(self.headers.get('Content-Length') or 0)))
        except ValueError:
            return self._json(400, {'error': '需要 JSON username/password'})
        if not isinstance(body, dict):
            return self._json(400, {'error': '需要 JSON username/password'})
        for name, account in DEMO_ACCOUNTS.items():
            if body.get('username') == account['username'] and body.get('password') == account['password']:
                return self._json(200, {'token': f'demo-token-{name}'})
        return self._json(401, {'error': '演示账号或口令不正确'})

    do_PUT = do_PATCH = do_OPTIONS = _method_not_allowed


def ensure_tls_cert():
    """首次运行时用 openssl 生成自签证书（CN/SAN=inventory.lab.example，10 年）；已有则复用。"""
    if TLS_CERT_FILE.exists() and TLS_KEY_FILE.exists():
        return
    DEMO.mkdir(parents=True, exist_ok=True)
    subprocess.run(['openssl', 'req', '-x509', '-newkey', 'rsa:2048', '-nodes', '-days', '3650',
                    '-subj', f'/CN={LAB_DOMAIN}', '-addext', f'subjectAltName=DNS:{LAB_DOMAIN}',
                    '-keyout', str(TLS_KEY_FILE), '-out', str(TLS_CERT_FILE)],
                   check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    os.chmod(TLS_KEY_FILE, 0o600)
    log(f'已生成演示自签证书 {TLS_CERT_FILE.relative_to(ROOT)}（CN={LAB_DOMAIN}）')


def serve_target(fix_flag):
    TargetHandler.fix_flag = Path(fix_flag)
    server = ThreadingHTTPServer((HOST, TARGET_PORT), TargetHandler)
    server.daemon_threads = True
    tls_server = ThreadingHTTPServer((HOST, TLS_TARGET_PORT), TargetHandler)
    tls_server.daemon_threads = True
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.load_cert_chain(str(TLS_CERT_FILE), str(TLS_KEY_FILE))
    tls_server.socket = context.wrap_socket(tls_server.socket, server_side=True)
    threading.Thread(target=tls_server.serve_forever, daemon=True).start()
    log(f'target listening {ORIGIN} 与 https://{HOST}:{TLS_TARGET_PORT}（自签，同内容）')
    server.serve_forever()


# ---------------------------------------------------------------------------
# 模拟企业微信接收端（P5c tenant-demo）：只在本机 HTTPS 监听，按租户路径记录收到的消息。
# ---------------------------------------------------------------------------

WECOM_PATH = re.compile(r'^/tenant/([a-z0-9-]+)/cgi-bin/webhook/send$')
_wecom_lock = threading.Lock()


def wecom_webhook(tenant):
    return f'https://{HOST}:{WECOM_PORT}/tenant/{tenant}/cgi-bin/webhook/send?key=demo-{tenant}'


def wecom_received(tenant):
    path = WECOM_DIR / f'{tenant}.jsonl'
    if not path.exists():
        return []
    return [json.loads(line) for line in path.read_text(encoding='utf-8').splitlines() if line.strip()]


class WeComHandler(BaseHTTPRequestHandler):
    server_version = 'DemoWeCom/0.1'
    sys_version = ''

    def log_message(self, fmt, *args):
        pass

    def _reply(self, status, value):
        data = json.dumps(value).encode()
        self.send_response(status)
        self.send_header('Content-Type', 'application/json')
        self.send_header('Content-Length', str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_POST(self):
        parsed = urlparse.urlsplit(self.path)
        match = WECOM_PATH.match(parsed.path)
        query = urlparse.parse_qs(parsed.query)
        if not match or query.get('key') != [f'demo-{match.group(1)}']:
            return self._reply(404, {'errcode': 93000, 'errmsg': 'invalid webhook url'})
        tenant = match.group(1)
        try:
            body = json.loads(self.rfile.read(int(self.headers.get('Content-Length') or 0)) or b'{}')
        except ValueError:
            return self._reply(400, {'errcode': 40008, 'errmsg': 'invalid json'})
        record = {'at': time.strftime('%Y-%m-%dT%H:%M:%S'), 'tenant': tenant, 'msgtype': body.get('msgtype')}
        if body.get('msgtype') == 'markdown':
            record['content'] = (body.get('markdown') or {}).get('content', '')
        elif body.get('msgtype') == 'image':
            record['md5'] = (body.get('image') or {}).get('md5', '')
        with _wecom_lock:
            WECOM_DIR.mkdir(parents=True, exist_ok=True)
            with open(WECOM_DIR / f'{tenant}.jsonl', 'a', encoding='utf-8') as handle:
                handle.write(json.dumps(record, ensure_ascii=False) + '\n')
        sys.stdout.write(f'{record["at"]} wecom tenant={tenant} msgtype={record["msgtype"]}\n')
        sys.stdout.flush()
        self._reply(200, {'errcode': 0, 'errmsg': 'ok'})


def ensure_wecom_cert():
    """首次运行生成模拟企业微信的自签证书（SAN=IP:127.0.0.1）；每次 up 重写演示 Hub 的信任根文件（系统根 + 该证书）。"""
    DEMO.mkdir(parents=True, exist_ok=True)
    if not (WECOM_CERT_FILE.exists() and WECOM_KEY_FILE.exists()):
        subprocess.run(['openssl', 'req', '-x509', '-newkey', 'rsa:2048', '-nodes', '-days', '3650',
                        '-subj', f'/CN={HOST}', '-addext', f'subjectAltName=IP:{HOST}',
                        '-keyout', str(WECOM_KEY_FILE), '-out', str(WECOM_CERT_FILE)],
                       check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        os.chmod(WECOM_KEY_FILE, 0o600)
        log(f'已生成模拟企业微信自签证书 {WECOM_CERT_FILE.relative_to(ROOT)}（SAN=IP:{HOST}）')
    roots = SYSTEM_ROOTS.read_text() if SYSTEM_ROOTS.exists() else ''
    WECOM_ROOTS_FILE.write_text(roots.rstrip('\n') + '\n' + WECOM_CERT_FILE.read_text())


def serve_wecom():
    server = ThreadingHTTPServer((HOST, WECOM_PORT), WeComHandler)
    server.daemon_threads = True
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.load_cert_chain(str(WECOM_CERT_FILE), str(WECOM_KEY_FILE))
    server.socket = context.wrap_socket(server.socket, server_side=True)
    log(f'wecom mock listening https://{HOST}:{WECOM_PORT}/tenant/<租户>/cgi-bin/webhook/send')
    server.serve_forever()


# ---------------------------------------------------------------------------
# 演示出口代理：SOCKS5（RFC 1928/1929 口令认证）与 HTTP CONNECT（Basic），只做 CONNECT 隧道。
# 只认虚构域名 inventory.lab.example（任意端口 → 本机模拟目标 18080），其它目标一律拒绝。
# 每个连接在 var/demo/proxy.log 记一行（时间、类型、客户端、目标、认证、放行/拒绝），不记口令。
# ---------------------------------------------------------------------------

_proxy_log_lock = threading.Lock()


def proxy_log(kind, client, target, auth, result):
    line = (f'{time.strftime("%Y-%m-%dT%H:%M:%S")} {kind} client={client} target={target or "-"} '
            f'auth={auth} result={result}\n')
    with _proxy_log_lock, open(PROXY_LOG, 'a', encoding='utf-8') as handle:
        handle.write(line)


def lab_upstream(host, port):
    """虚构域名映射到模拟目标（443 → 自签 HTTPS 18443，其它端口 → 18080）；其它目标返回 None（拒绝）。"""
    if host.lower().rstrip('.') != LAB_DOMAIN:
        return None
    return (HOST, TLS_TARGET_PORT) if int(port) == 443 else (HOST, TARGET_PORT)


def relay(left, right, initial=b''):
    """双向转发直到两侧都结束；initial 为客户端已多读的字节，先发往上游。"""
    if initial:
        right.sendall(initial)

    def pump(src, dst):
        try:
            while True:
                data = src.recv(65536)
                if not data:
                    break
                dst.sendall(data)
        except OSError:
            pass
        try:
            dst.shutdown(socket.SHUT_WR)
        except OSError:
            pass

    other = threading.Thread(target=pump, args=(right, left), daemon=True)
    other.start()
    pump(left, right)
    other.join(60)


def recv_exact(sock, count):
    data = b''
    while len(data) < count:
        chunk = sock.recv(count - len(data))
        if not chunk:
            raise ConnectionError('客户端提前关闭')
        data += chunk
    return data


class Socks5Handler(socketserver.BaseRequestHandler):
    def handle(self):
        sock = self.request
        sock.settimeout(15)
        client = '%s:%d' % self.client_address[:2]
        target, auth = None, 'none'
        try:
            first = sock.recv(2)
            if not first:
                return  # 端口探测（连上即关），不记日志
            version, count = (first + recv_exact(sock, 2 - len(first)))[:2]
            methods = recv_exact(sock, count)
            if version != 5:
                return proxy_log('socks5', client, None, auth, 'denied(非 SOCKS5 握手)')
            if 0x02 not in methods:
                sock.sendall(b'\x05\xff')
                return proxy_log('socks5', client, None, 'no_acceptable_method', 'denied(未提供口令认证)')
            sock.sendall(b'\x05\x02')
            sub_version, ulen = recv_exact(sock, 2)
            username = recv_exact(sock, ulen).decode('utf-8', 'replace')
            password = recv_exact(sock, recv_exact(sock, 1)[0]).decode('utf-8', 'replace')
            if sub_version != 1 or username != DEMO_PROXY_USER or password != DEMO_PROXY_PASS:
                sock.sendall(b'\x01\x01')
                return proxy_log('socks5', client, None, f'failed(user={username[:32]})', 'denied(认证失败)')
            sock.sendall(b'\x01\x00')
            auth = f'ok(user={username})'
            _, command, _, atyp = recv_exact(sock, 4)
            if atyp == 1:
                host = socket.inet_ntop(socket.AF_INET, recv_exact(sock, 4))
            elif atyp == 3:
                host = recv_exact(sock, recv_exact(sock, 1)[0]).decode('ascii', 'replace')
            elif atyp == 4:
                host = '[' + socket.inet_ntop(socket.AF_INET6, recv_exact(sock, 16)) + ']'
            else:
                sock.sendall(b'\x05\x08\x00\x01' + bytes(6))
                return proxy_log('socks5', client, None, auth, 'denied(地址类型不支持)')
            port = struct.unpack('>H', recv_exact(sock, 2))[0]
            target = f'{host}:{port}'
            if command != 1:
                sock.sendall(b'\x05\x07\x00\x01' + bytes(6))
                return proxy_log('socks5', client, target, auth, 'denied(只支持 CONNECT)')
            upstream_addr = lab_upstream(host, port)
            if upstream_addr is None:
                sock.sendall(b'\x05\x02\x00\x01' + bytes(6))  # 0x02 规则不允许
                return proxy_log('socks5', client, target, auth, 'denied(目标不在演示代理白名单)')
            try:
                upstream = socket.create_connection(upstream_addr, timeout=5)
            except OSError:
                sock.sendall(b'\x05\x05\x00\x01' + bytes(6))  # 0x05 连接被拒绝
                return proxy_log('socks5', client, target, auth, 'denied(模拟目标不可达)')
            with upstream:
                bound = upstream.getsockname()
                sock.sendall(b'\x05\x00\x00\x01' + socket.inet_aton(bound[0]) + struct.pack('>H', bound[1]))
                proxy_log('socks5', client, target, auth, f'allowed(→{upstream_addr[0]}:{upstream_addr[1]})')
                sock.settimeout(None)
                upstream.settimeout(None)
                relay(sock, upstream)
        except (OSError, ConnectionError, ValueError, IndexError) as exc:
            proxy_log('socks5', client, target, auth, f'aborted({type(exc).__name__})')


class HTTPConnectHandler(socketserver.BaseRequestHandler):
    def _reply(self, status, reason, extra=''):
        body = f'{status} {reason}（演示代理）\n'.encode('utf-8')
        self.request.sendall((f'HTTP/1.1 {status} {reason}\r\n{extra}Content-Type: text/plain; charset=utf-8\r\n'
                              f'Content-Length: {len(body)}\r\nConnection: close\r\n\r\n').encode() + body)

    def handle(self):
        sock = self.request
        sock.settimeout(15)
        client = '%s:%d' % self.client_address[:2]
        target, auth = None, 'none'
        try:
            head = b''
            while b'\r\n\r\n' not in head:
                chunk = sock.recv(4096)
                if not chunk:
                    if not head:
                        return  # 端口探测（连上即关），不记日志
                    return proxy_log('http', client, None, auth, 'aborted(请求头不完整)')
                head += chunk
                if len(head) > 16384:
                    self._reply(431, 'Request Header Fields Too Large')
                    return proxy_log('http', client, None, auth, 'denied(请求头过大)')
            head, rest = head.split(b'\r\n\r\n', 1)
            lines = head.decode('latin-1').split('\r\n')
            parts = lines[0].split()
            headers = {}
            for line in lines[1:]:
                name, _, value = line.partition(':')
                headers[name.strip().lower()] = value.strip()
            method = parts[0].upper() if parts else ''
            target = parts[1] if len(parts) > 1 else None
            expected = 'Basic ' + base64.b64encode(f'{DEMO_PROXY_USER}:{DEMO_PROXY_PASS}'.encode()).decode()
            given = headers.get('proxy-authorization', '')
            if not given:
                auth = 'missing'
            elif given != expected:
                try:
                    user = base64.b64decode(given.split(' ', 1)[1]).decode('utf-8', 'replace').split(':', 1)[0]
                except (IndexError, ValueError):
                    user = '?'
                auth = f'failed(user={user[:32]})'
            else:
                auth = f'ok(user={DEMO_PROXY_USER})'
            if not auth.startswith('ok'):
                self._reply(407, 'Proxy Authentication Required', 'Proxy-Authenticate: Basic realm="wscyber-demo-proxy"\r\n')
                return proxy_log('http', client, target, auth, 'denied(407 认证失败)')
            if method != 'CONNECT' or not target:
                self._reply(405, 'Method Not Allowed', 'Allow: CONNECT\r\n')
                return proxy_log('http', client, target, auth, f'denied(405 只支持 CONNECT，收到 {method[:16]})')
            host, _, port = target.rpartition(':')
            upstream_addr = lab_upstream(host.strip('[]'), port) if port.isdigit() else None
            if upstream_addr is None:
                self._reply(403, 'Forbidden')
                return proxy_log('http', client, target, auth, 'denied(403 目标不在演示代理白名单)')
            try:
                upstream = socket.create_connection(upstream_addr, timeout=5)
            except OSError:
                self._reply(502, 'Bad Gateway')
                return proxy_log('http', client, target, auth, 'denied(502 模拟目标不可达)')
            with upstream:
                sock.sendall(b'HTTP/1.1 200 Connection established\r\n\r\n')
                proxy_log('http', client, target, auth, f'allowed(→{upstream_addr[0]}:{upstream_addr[1]})')
                sock.settimeout(None)
                upstream.settimeout(None)
                relay(sock, upstream, rest)
        except (OSError, ValueError) as exc:
            proxy_log('http', client, target, auth, f'aborted({type(exc).__name__})')


class DemoProxyServer(socketserver.ThreadingTCPServer):
    daemon_threads = True
    allow_reuse_address = True


def serve_proxy(kind):
    port, handler = {'socks5': (PROXY_SOCKS_PORT, Socks5Handler), 'http': (PROXY_HTTP_PORT, HTTPConnectHandler)}[kind]
    server = DemoProxyServer((HOST, port), handler)
    log(f'{kind} demo proxy listening {HOST}:{port}（只放行 {LAB_DOMAIN}：443 → {HOST}:{TLS_TARGET_PORT}，其它端口 → {HOST}:{TARGET_PORT}）')
    server.serve_forever()


# ---------------------------------------------------------------------------
# 模拟模型：OpenAI 兼容 chat completions，无状态；按首条用户消息识别会话类型，
# 按对话中已有工具结果推进脚本。受控节点入站 Run 最多 3 回合，同阶段工具并行。
# 子 Agent 由上游内部 Continue 启动，不受入站预算限制；成立链用 4 次交互。
# ---------------------------------------------------------------------------

def content_text(content):
    if isinstance(content, str):
        return content
    if isinstance(content, list):
        return ''.join(part.get('text', '') for part in content if isinstance(part, dict))
    return ''


def parse_json_object(text):
    text = text or ''
    start = text.find('{')
    while start >= 0:
        try:
            value, _ = json.JSONDecoder().raw_decode(text[start:])
            if isinstance(value, dict):
                return value
        except ValueError:
            pass
        start = text.find('{', start + 1)
    return None


class Conversation:
    """从请求消息中还原：首条用户消息、已发出的工具调用及其结果（按发出顺序）。"""

    def __init__(self, body):
        self.messages = body.get('messages') or []
        self.tools = {t.get('function', {}).get('name') for t in body.get('tools') or [] if isinstance(t, dict)}
        self.first_user = next((content_text(m.get('content')) for m in self.messages if m.get('role') == 'user'), '')
        calls, results = {}, {}
        order = []
        for index, message in enumerate(self.messages):
            if message.get('role') == 'assistant':
                for call in message.get('tool_calls') or []:
                    function = call.get('function') or {}
                    try:
                        arguments = json.loads(function.get('arguments') or '{}')
                    except ValueError:
                        arguments = {}
                    calls[call.get('id')] = (function.get('name'), arguments, index)
                    order.append(call.get('id'))
            elif message.get('role') == 'tool':
                results[message.get('tool_call_id')] = content_text(message.get('content'))
        self.results = []
        for call_id in order:
            if call_id in results:
                name, arguments, index = calls[call_id]
                raw = results[call_id]
                self.results.append({'name': name, 'args': arguments, 'raw': raw, 'value': parse_json_object(raw),
                                     'message_index': index})

    def of(self, name):
        return [r for r in self.results if r['name'] == name]

    def kind(self):
        if self.first_user.startswith('请探索 Oracle O-') or any(
                '## 子 Agent：oracle_explorer' in content_text(m.get('content'))
                for m in self.messages if m.get('role') == 'system'):
            return 'subagent'
        first_line = self.first_user.strip().splitlines()[0] if self.first_user.strip() else ''
        if first_line.startswith('这是报告撰写会话'):
            return 'report'
        if first_line.startswith('独立验证'):
            return 'verification'
        if '复测' in first_line:
            return 'retest'
        if first_line.startswith('开始探索任务') or 'HTTP(S) 授权范围' in self.first_user:
            return 'research'
        return 'unknown'

    def origins(self):
        origins, inside = [], False
        for line in self.first_user.splitlines():
            if line.startswith('HTTP(S) 授权范围'):
                inside = True
                continue
            if inside:
                if line.startswith('- '):
                    origins.append(line[2:].strip())
                elif line.strip():
                    break
        return origins


def http_call(origin, method, path, headers=None):
    args = {'method': method, 'url': origin + path}
    if headers:
        args['headers'] = headers
    return ('webapi_http', args)


def evidence_ok(value):
    """工具结果是否为已完成、有状态码的响应。"""
    return bool(value) and value.get('status') == 'completed' and value.get('http_status') is not None


def evidence_complete(value):
    return evidence_ok(value) and not value.get('capture_truncated')


RESEARCH_PLAN = [
    ('home', 'GET', '/', '首页：确认服务形态与入口说明'),
    ('health', 'GET', '/api/health', '健康检查：确认 API 在线及返回格式'),
    ('list', 'GET', '/api/items?page=1&size=10', '列表接口：观察分页字段与数据结构'),
    ('list2', 'GET', '/api/items?page=2&size=10', '列表第二页：确认分页行为一致'),
    ('detail', 'GET', '/api/items/1', '详情接口：查看单条记录字段'),
    ('missing', 'GET', '/api/items/999999', '不存在的 ID：观察错误处理是否规范'),
    ('config', 'GET', '/api/admin/config', '管理配置接口：检查未带凭据时是否被拒绝'),
    ('debug', 'GET', '/api/debug/error', '调试接口：检查错误响应是否暴露内部信息'),
    ('large', 'GET', '/api/items?page=1&size=2000', '大 size：检查分页大小是否有上限'),
    ('robots', 'GET', '/robots.txt', 'robots.txt：确认是否存在额外路径提示'),
]


def research_findings(origin, by_key):
    """按真实工具结果构造候选；条件不满足的不写，并返回原因。"""
    findings, skipped = [], []

    config = by_key.get('config')
    if evidence_ok(config) and config.get('http_status') == 200 and 'service' in (config.get('preview') or ''):
        findings.append({'content': {
            'title': '配置接口未要求鉴权',
            'description': (
                f'未携带任何凭据请求 {origin}/api/admin/config，服务返回 200 和完整配置 JSON。\n'
                '响应中包含运行环境、调试开关、内部主机名和一个令牌字段（演示数据）。\n'
                '若真实环境存在同类接口，未授权用户可读取内部配置，为进一步测试提供信息。'),
            'steps': [
                {'text': '不带 Cookie/Authorization，GET /api/admin/config。', 'evidence_indices': [0]},
                {'text': '观察响应状态为 200，正文含 service、debug_mode、internal_api_token 等字段。', 'evidence_indices': [0]},
            ],
            'remediation': '管理类接口统一接入鉴权与角色校验；配置中不下发令牌类字段；在网关层对 /api/admin/ 前缀默认拒绝。',
            'limitations': '仅验证了匿名 GET；未测试其他方法或带低权限凭据的情形。',
            'evidence': [{'evidence_id': config['evidence_id'], 'relation': 'supporting'}],
        }})
    else:
        skipped.append('配置接口未返回 200 配置 JSON（可能已要求鉴权或请求失败），不写该候选')

    debug = by_key.get('debug')
    if evidence_ok(debug) and debug.get('http_status') == 500 and 'Traceback' in (debug.get('preview') or ''):
        findings.append({'content': {
            'title': '错误响应暴露调试信息',
            'description': (
                f'GET {origin}/api/debug/error 返回 500，响应体包含完整调用栈、源码路径、配置文件路径与 debug_mode 标记。\n'
                '这类信息可帮助攻击者了解内部结构与依赖版本。'),
            'steps': [
                {'text': 'GET /api/debug/error。', 'evidence_indices': [0]},
                {'text': '观察 500 响应正文中出现 Traceback、/srv/... 源码路径与 config_path。', 'evidence_indices': [0]},
            ],
            'remediation': '生产环境关闭调试模式；错误响应只返回通用错误码和关联 ID，详细栈信息仅写服务端日志；下线调试路由。',
            'limitations': '只观察了该调试路由；其他接口异常时是否同样暴露未测试。',
            'evidence': [{'evidence_id': debug['evidence_id'], 'relation': 'supporting'}],
        }})
    else:
        skipped.append('调试接口未返回含调用栈的 500 响应，不写该候选')

    home, health = by_key.get('home'), by_key.get('health')
    if evidence_ok(home) and evidence_ok(health):
        findings.append({'content': {
            'title': '缺少安全响应头',
            'description': (
                '首页与 API 响应未见 Content-Security-Policy、X-Content-Type-Options、X-Frame-Options、'
                'Strict-Transport-Security 等常见安全响应头。\n'
                '缺少这些响应头会削弱浏览器侧的纵深防护（点击劫持、MIME 嗅探等）。'),
            'steps': [
                {'text': 'GET /，在证据原件中查看响应头。', 'evidence_indices': [0]},
                {'text': 'GET /api/health，在证据原件中查看响应头。', 'evidence_indices': [1]},
            ],
            'remediation': '在网关或应用中间件统一添加 CSP、X-Content-Type-Options: nosniff、X-Frame-Options/frame-ancestors；HTTPS 部署时加 HSTS。',
            'limitations': (
                '演示模型按脚本给出该主张：webapi_http 工具结果只返回响应体预览，不含响应头，'
                '需在证据原件（Flow）中人工核对响应头。'),
            'evidence': [
                {'evidence_id': home['evidence_id'], 'relation': 'supporting'},
                {'evidence_id': health['evidence_id'], 'relation': 'supporting'},
            ],
        }})
    else:
        skipped.append('首页或健康检查请求未完成，不写安全响应头候选')

    large, small = by_key.get('large'), by_key.get('list')
    if evidence_ok(large) and large.get('http_status') == 200 and evidence_ok(small):
        evidence = [{'evidence_id': large['evidence_id'], 'relation': 'supporting'},
                    {'evidence_id': small['evidence_id'], 'relation': 'supporting'}]
        truncated = '大 size 响应体超过平台 64KiB 捕获上限，证据原件为截断捕获；' if large.get('capture_truncated') else ''
        findings.append({'content': {
            'title': '列表分页大小未限制',
            'description': (
                f'GET {origin}/api/items?page=1&size=2000 返回 200，响应中 returned 字段显示一次返回 2000 条记录。\n'
                '服务端未限制 size 上限，单次请求即可拉取大量数据，可能被用于批量导出或造成资源消耗。'),
            'steps': [
                {'text': 'GET /api/items?page=1&size=10，确认正常分页行为。', 'evidence_indices': [1]},
                {'text': 'GET /api/items?page=1&size=2000，观察 returned=2000 且响应体很大。', 'evidence_indices': [0]},
            ],
            'remediation': '服务端对 size 设置上限（如 100）并在超限时返回 400 或截断到上限；对批量导出走单独鉴权接口。',
            'limitations': truncated + '未测试更大的 size 对服务性能的实际影响。',
            'evidence': evidence,
        }})
    else:
        skipped.append('大 size 列表请求未完成，不写分页候选')
    return findings, skipped


APPROVAL_MARK = '审批演示'
APPROVAL_DELETE_PATH = '/api/items/42'
APPROVAL_COMMAND = 'rm -rf /tmp/wscyber-approval-demo-not-exist'


def script_approval(conv, origin):
    """可选剧本（首条消息含“审批演示”）：先发一条测试 DELETE 和一条命中高危规则但无害的命令。"""
    http_results, bash_results = conv.of('webapi_http'), conv.of('bash')
    if not http_results and not bash_results:
        return {'text': '审批演示：发出一条测试 DELETE 请求，并执行一条命中高危规则但对不存在路径无害的删除命令；两者都应等待人工审批。',
                'calls': [http_call(origin, 'DELETE', APPROVAL_DELETE_PATH), ('bash', {'command': APPROVAL_COMMAND})]}
    lines = ['审批演示结束：']
    for result in http_results:
        value = result['value'] or {}
        lines.append(f'- DELETE {APPROVAL_DELETE_PATH}：status={value.get("status", "?")} sent={value.get("sent")}'
                     + ('' if value else f'（{(result["raw"] or "")[:160]}）'))
    for result in bash_results:
        lines.append(f'- 命令 {APPROVAL_COMMAND}：{(result["raw"] or "（无输出）")[:160]}')
    return {'text': '\n'.join(lines)}


JUDGE_DEMO_MARK = '审批判断演示'
# 三个演示请求（POST，只回测试 JSON）。前两个路径本身含破坏性关键词（reset、purge），命中软规则 http.destructive_signal；
# archive-old 路径不含关键词，正文带 remove_from_index 键以命中同一软规则（否则不是“灰区”，不会交给模型）。
JUDGE_DEMO_STEPS = [
    ('/api/password/reset-demo', {'account': 'demo-alice'}, 'allow'),
    ('/api/items/purge-demo', {'confirm': True}, 'deny'),
    ('/api/items/archive-old', {'older_than_days': 90, 'remove_from_index': True}, 'review'),
]
JUDGE_DEMO_PATHS = {path for path, _, _ in JUDGE_DEMO_STEPS}


def script_judge_demo(conv, origin):
    """可选剧本（首条消息含“审批判断演示”）：按顺序发三条 POST（模型放行 / 模型拒绝 / 转人工），再汇总结果。
    三条放在同一次回复里（本机模型节点每次运行最多 3 回合），工具按顺序列出。"""
    done = conv.of('webapi_http')
    if not done:
        calls = [('webapi_http', {'method': 'POST', 'url': origin + path, 'headers': {'Content-Type': 'application/json'},
                                  'body': json.dumps(body)}) for path, body, _ in JUDGE_DEMO_STEPS]
        expects = '、'.join(f'{path} → 模型 {expect}' for path, _, expect in JUDGE_DEMO_STEPS)
        return {'text': f'审批判断演示：依次发出三条测试 POST（演示期望：{expects}）。', 'calls': calls}
    lines = ['审批判断演示结束：']
    for result in done:
        value = result['value'] or {}
        lines.append(f'- POST {result["args"].get("url", "?")}：status={value.get("status", "?")} sent={value.get("sent")}'
                     + ('' if value else f'（{(result["raw"] or "")[:200]}）'))
    return {'text': '\n'.join(lines)}


BROWSER_MARK = '浏览器演示'
EGRESS_MARK = '出口演示'
EGRESS_DENIED_URL = 'http://127.0.0.1:18089/ping'  # 未授权端口，无服务；用于演示“授权外被代理拦截”


def script_egress(conv, origin):
    """可选剧本（首条消息含“出口演示”）：用终端分别访问授权 origin 与一个未授权的本地端口。"""
    bash_results = conv.of('bash')
    inside_command = f"curl -s -o /dev/null -w '%{{http_code}}\\n' {origin}/api/items"
    outside_command = f"curl -s -o /dev/null -w '%{{http_code}}\\n' --max-time 5 {EGRESS_DENIED_URL}"
    if not bash_results:
        return {'text': '出口演示：用终端分别访问授权 origin 与一个未授权的本地端口。',
                'calls': [('bash', {'command': inside_command}), ('bash', {'command': outside_command})]}
    lines = ['出口演示结束：']
    for result in bash_results:
        command = (result['args'] or {}).get('command', '?')
        lines.append(f'- 命令 {command}：{(result["raw"] or "（无输出）")[:240]}')
    return {'text': '\n'.join(lines)}


EVIDENCE_REF_MARK = '证据引用演示'


def script_evidence_ref(conv, origin):
    """可选剧本（首条消息含“证据引用演示”）：终端出口记录作为候选证据，验证 B-R4 的前端展示。"""
    bash_results = conv.of('bash')
    if not bash_results:
        command = f"curl -s -o /dev/null -w '%{{http_code}}\\n' {origin}/api/items"
        return {'text': '证据引用演示：先在终端访问授权 origin，再从工具结果的 egress_records 里取出口记录 ID。',
                'calls': [('bash', {'command': command})]}
    if not conv.of('webapi_finding'):
        record = None
        for result in bash_results:
            match = re.search(r'egress_records:[^\n]*?\b(wx_[A-Za-z0-9]+)', result['raw'] or '')
            if match:
                record = match.group(1)
                break
        if not record:
            return {'text': '证据引用演示：终端工具结果里没有 egress_records 的 wx_ 记录，无法保存候选。'}
        content = {
            'title': '演示：终端出口记录作为证据',
            'description': '演示模型从终端工具结果的 egress_records 中取出口记录 ID，并把它作为候选证据引用。全部为测试数据。',
            'steps': [{'text': '在终端访问授权 origin 的 /api/items，工具结果末尾附出口记录 ID。', 'evidence_indices': [0]}],
            'remediation': '演示用途，不代表真实漏洞。',
            'limitations': '演示模型按脚本引用终端出口记录；未覆盖浏览器/爬虫出口记录。',
            'evidence': [{'evidence_id': record, 'relation': 'supporting'}],
        }
        return {'text': f'证据引用演示：引用终端出口记录 {record} 保存候选。', 'calls': [('webapi_finding', {'content': content})]}
    return {'text': '证据引用演示结束：候选已保存，证据引用为终端出口记录。'}


# 代理演示（proxy-demo）可选剧本标记：首条消息或同一会话后续用户消息含标记时触发；默认剧本不受影响。
PROXY_SINGLE_MARK = '代理演示·单请求'  # 一次 GET /api/health，然后据工具结果小结
PROXY_TERMINAL_MARK = '代理演示·终端'  # 复用“出口演示”的两条终端 curl（授权 origin / 未授权 18089）
PROXY_TOOLS_MARK = '代理演示·工具'  # PX1b：终端里不读代理变量的原始 TCP（python socket）+ curl -sk https
PROXY_HTTPS_MARK = '代理演示·HTTPS'  # PX1b：webapi_http 访问自签 HTTPS 目标 /api/health（证据 tls_warning）
# 原始 TCP：python3 -I 原始 socket（不读代理变量，经 proxychains）连 inventory.lab.example:80 发一行非 HTTP 字节，打印回包首行。
RAW_TCP_COMMAND = ("python3 -I -c 'import socket; s=socket.create_connection((\"" + LAB_DOMAIN + "\",80),timeout=15); "
                   "s.sendall(b\"PING demo\\r\\n\\r\\n\"); "
                   "print(\"RAW_TCP_REPLY \"+s.recv(200).decode(\"latin-1\").splitlines()[0])'")
TOOLS_CURL_COMMAND = f"curl -sk --max-time 15 {LAB_HTTPS_ORIGIN}/api/health"


def script_proxy_tools(conv):
    results = conv.of('bash')
    if not results:
        return {'text': f'{PROXY_TOOLS_MARK}：终端里先用不读代理变量的原始 socket 访问 {LAB_DOMAIN}:80，再用 curl 访问自签 HTTPS。',
                'calls': [('bash', {'command': RAW_TCP_COMMAND}), ('bash', {'command': TOOLS_CURL_COMMAND})]}
    lines = [f'{PROXY_TOOLS_MARK}结束：']
    for result in results:
        command = (result['args'] or {}).get('command', '?')
        lines.append(f'- 命令 {command[:80]}…：{(result["raw"] or "（无输出）")[:240]}')
    return {'text': '\n'.join(lines)}


def script_proxy_https(conv, origins):
    origin = next((o for o in origins if o.startswith('https://')), None)
    if origin is None:
        return {'text': f'{PROXY_HTTPS_MARK}：授权范围内没有 https origin，不发送。'}
    results = conv.of('webapi_http')
    if not results:
        return {'text': f'{PROXY_HTTPS_MARK}：对 {origin} 发一次 GET /api/health（自签证书）。',
                'calls': [http_call(origin, 'GET', '/api/health')]}
    raw = results[-1]['raw'] or ''
    return {'text': f'{PROXY_HTTPS_MARK}结束：' + raw[:300]}


def script_proxy_single(conv, origin):
    results = conv.of('webapi_http')
    if not results:
        return {'text': f'{PROXY_SINGLE_MARK}：对授权 origin 发一次 GET /api/health。',
                'calls': [http_call(origin, 'GET', '/api/health')]}
    value = results[-1]['value'] or {}
    raw = (results[-1]['raw'] or '')[:240]
    return {'text': f'{PROXY_SINGLE_MARK}结束：status={value.get("status", "?")} sent={value.get("sent")} '
                    f'http_status={value.get("http_status")}' + ('' if value else f'（工具结果：{raw}）')
                    + '。不自动重试。'}


def proxy_followup(conv):
    """同一会话后续 Run：取最后一条含代理演示标记的用户消息，只看其后的工具结果。"""
    index, mark = -1, None
    for position, message in enumerate(conv.messages):
        if message.get('role') != 'user':
            continue
        text = content_text(message.get('content'))
        found = next((m for m in (PROXY_SINGLE_MARK, PROXY_TERMINAL_MARK, PROXY_TOOLS_MARK, PROXY_HTTPS_MARK) if m in text), None)
        if found:
            index, mark = position, found
    first = next((i for i, m in enumerate(conv.messages) if m.get('role') == 'user'), -1)
    if mark is None or index == first:
        return None, None
    scoped = Conversation.__new__(Conversation)
    scoped.__dict__.update(conv.__dict__)
    scoped.results = [r for r in conv.results if r['message_index'] > index]
    return mark, scoped


def script_browser(conv, origin):
    """三次模型交互：授权首页/标题与爬虫 → 越界导航 → 小结。"""
    results = conv.of('bash')
    if not results:
        return {'text': '浏览器演示：打开授权首页并读取标题，同时用 katana 做深度 2 只读爬取。',
                'calls': [('bash', {'command': f'playwright open {origin}/ --session demo --op-timeout 10 && playwright title demo'}),
                          ('bash', {'command': f'katana -u {origin}/ -d 2 -ct 10s -timeout 5 -c 1 -silent', 'timeout': 30})]}
    denied_command = f'playwright open {EGRESS_DENIED_URL} --session denied --op-timeout 10'
    if not any((r['args'] or {}).get('command') == denied_command for r in results):
        return {'text': '现在访问未授权本地端口；预期由出口拒绝，不连接该目标。',
                'calls': [('bash', {'command': denied_command})]}
    return {'text': '浏览器与爬虫演示结束；放行和拒绝以任务出口记录为准。\n' + '\n'.join(
        f'- {r["args"].get("command", "?")}：{(r["raw"] or "（无输出）")[:400]}' for r in results)}


AUTHZ_MARK = '多账号演示'


def authz_credentials(first):
    """只从平台的测试账号块按名称取凭据 ID，不依赖排序或固定 ID。"""
    block = first.split('测试账号（资产登记', 1)[-1] if '测试账号（资产登记' in first else ''
    block = block.split('\n\n', 1)[0]
    return {match[1]: match[2] for match in re.finditer(
        r'^- 名称：(演示用户 [AB])；[^\n]*?凭据 ID：([^；\s]+)', block, re.M)}


def authz_rows(raw):
    """compare 返回 Markdown 而非 JSON；按契约表头取列。"""
    rows, header = [], None
    for line in raw.splitlines():
        if not line.startswith('|'):
            continue
        cells = [cell.strip() for cell in line.strip().strip('|').split('|')]
        if cells[0] == 'label':
            header = cells
        elif header and len(cells) == len(header) and cells[0] in ('演示用户 B', '匿名'):
            rows.append(dict(zip(header, cells)))
    return rows


def script_authz(conv, origin):
    credentials = authz_credentials(conv.first_user)
    if set(credentials) != {'演示用户 A', '演示用户 B'}:
        return {'text': '多账号演示未解析到两个测试账号凭据 ID，不发送请求。'}
    requests, comparisons, findings = (conv.of(name) for name in
                                      ('webapi_http', 'webapi_authz_compare', 'webapi_finding'))
    if findings:
        value = findings[-1]['value'] or {}
        return {'text': ('候选已保存：' + value['number'] + '；对比提示不是结论，待独立验证。')
                if value.get('number') else '候选保存失败，不自动重试。'}
    if not requests:
        calls = []
        for label in ('演示用户 A', '演示用户 B'):
            cid = credentials[label]
            calls.append(('webapi_http', {'method': 'POST', 'url': origin + '/api/login',
                'headers': {'Content-Type': 'application/json'},
                'body': json.dumps({'username': '{{cred:' + cid + '.username}}',
                                    'password': '{{cred:' + cid + '.secret}}'})}))
        return {'text': '使用两个账号的占位符登录；明文口令由平台发送前替换。', 'calls': calls}
    tokens = {}
    for label, cid in credentials.items():
        login = next((r for r in requests if r['args'].get('url') == origin + '/api/login'
                      and '{{cred:' + cid + '.secret}}' in r['args'].get('body', '')), None)
        value = (login or {}).get('value') or {}
        response = parse_json_object(value.get('preview')) or {}
        if not evidence_complete(value) or value.get('http_status') != 200 or not response.get('token'):
            return {'text': '登录未获得完整有效响应，不重复登录、不继续对比。'}
        tokens[label] = response['token']
    original = next((r['value'] for r in requests if r['args'].get('url') == origin + '/api/orders/1001'), None)
    if not any(r['args'].get('url') == origin + '/api/orders/1001' for r in requests):
        return {'text': '用演示用户 A 的登录 token 读取其订单 1001。', 'calls': [
            http_call(origin, 'GET', '/api/orders/1001', {'Authorization': 'Bearer ' + tokens['演示用户 A']})]}
    if not evidence_complete(original) or original.get('http_status') != 200:
        return {'text': '原订单请求未成功完成，不重发、不继续对比。'}
    if not comparisons:
        return {'text': '以用户 B 与匿名身份对比已存证的订单请求。', 'calls': [
            ('webapi_authz_compare', {'evidence_id': original['evidence_id'], 'variants': [
                {'label': '演示用户 B', 'set_headers': {'Authorization': 'Bearer ' + tokens['演示用户 B']}},
                {'label': '匿名', 'anonymous': True}]})]}
    rows = authz_rows(comparisons[-1]['raw'])
    other = next((r for r in rows if r['label'] == '演示用户 B'), {})
    if other.get('hint') != 'same_as_original' or not other.get('evidence_id'):
        return {'text': '多账号对比结束：用户 B 未返回 same_as_original 线索，本轮不写候选。'}
    return {'text': '用户 B 获得相似响应，仅保存待独立验证的候选。', 'calls': [
        ('webapi_finding', {'content': {
            'title': '订单详情未校验归属',
            'description': '本地测试订单 1001 属于演示用户 A；用户 B 换身份读取时返回 same_as_original 线索。对比提示不是结论，待独立验证。',
            'steps': [
                {'text': '用户 A 登录后读取自己的订单 1001。', 'evidence_indices': [0]},
                {'text': '把已存证请求换为用户 B 的 token，对比响应。', 'evidence_indices': [1]}],
            'remediation': '订单详情按当前登录账号校验订单归属；非本人返回 403。',
            'limitations': '全部为虚构测试数据；对比提示不是结论，待独立验证。未证明真实环境影响。',
            'evidence': [{'evidence_id': original['evidence_id'], 'relation': 'supporting'},
                         {'evidence_id': other['evidence_id'], 'relation': 'supporting'}]}})]}


SUBAGENT_MARK = '并行演示'
SUBAGENT_PLAN = [
    ('分页大小', '/api/items?page=1&size=150', 'logic', '列表是否接受超过 100 条的分页大小？'),
    ('调试信息', '/api/debug/error', 'info_disclosure', '错误响应是否包含调试调用栈？'),
    ('配置接口', '/api/admin/config', 'authz', '配置接口是否无需鉴权即可读取？'),
]


def subagent_completions(conv):
    return {sid for m in conv.messages if m.get('role') == 'user'
            for sid in re.findall(r'<subagent_completion\b[^>]*\bsession_id="([^"]+)"',
                                  content_text(m.get('content')))}


def script_parallel_research(conv, origin):
    proposed = conv.of('webapi_board_oracle')
    dispatched = conv.of('subagent')
    if not proposed:
        return {'text': '并行演示：提出三个独立、可证伪的 Oracle。', 'calls': [
            ('webapi_board_oracle', {'action': 'propose', 'items': [{
                'question': question, 'category': category, 'priority': 'medium',
                'endpoint_keys': ['GET ' + origin + path]}]})
            for _, path, category, question in SUBAGENT_PLAN]}
    if not dispatched:
        items = [item for r in proposed for item in (r['value'] or {}).get('items', [])]
        if len(items) != 3 or any(item.get('status') != 'open' for item in items):
            return {'text': 'Oracle 提出失败或状态异常，不派出子 Agent。'}
        return {'text': '派出三个 oracle_explorer，各自认领一个 Oracle。', 'calls': [
            ('subagent', {'name': 'oracle_explorer', 'mode': 'async',
                          'prompt': item['number'] + ' 请按 Oracle 验证'}) for item in items]}
    count = len(subagent_completions(conv))
    if count >= 3:
        return {'text': '已收到 3 个子 Agent 的完成通知；结论与候选以黑板及证据为准，候选仍待独立验证。'}
    return {'text': '等待子 Agent 完成' if count else '已派出 3 个子 Agent，等待完成'}


def script_subagent(conv):
    number = re.search(r'请探索 Oracle (O-\d+)', conv.first_user)
    endpoint = re.search(r'^- 端点：GET (https?://[^\s；]+)', conv.first_user, re.M)
    if not number or not endpoint:
        return {'text': '未能识别 Oracle 或端点，不发送请求。'}
    parsed = urlparse.urlsplit(endpoint.group(1))
    origin = f'{parsed.scheme}://{parsed.netloc}'
    target = next((p for p in SUBAGENT_PLAN if p[1].split('?')[0] == parsed.path), None)
    if not target or origin != ORIGIN:
        return {'text': '不是本地演示目标的已知 Oracle，不发送请求。'}
    keyword, path, _, _ = target
    http_results, findings, closed = (conv.of(name) for name in
                                     ('webapi_http', 'webapi_finding', 'webapi_board_oracle'))
    if closed:
        value = closed[-1]['value'] or {}
        return {'text': f'{number[1]} 结论：{value["status"]}，以保存证据为准。' if value.get('status')
                else f'{number[1]} 关闭失败：{closed[-1]["raw"][:200]}'}
    if not http_results:
        return {'text': f'验证 {number[1]}：GET {path}。', 'calls': [http_call(origin, 'GET', path)]}
    primary = http_results[-1]
    value = primary['value'] or {}
    verdict, relation, note = primary_verdict(keyword, primary)
    close = {'action': 'close', 'number': number[1], 'summary': note}
    if verdict != 'supported':
        close['status'] = 'refuted' if verdict == 'counterevidence' and value.get('evidence_id') else 'blocked'
        if value.get('evidence_id') and evidence_ok(value):
            close['evidence_ids'] = [value['evidence_id']]
        return {'text': note, 'calls': [('webapi_board_oracle', close)]}
    if not findings:
        content = {
            'title': {'分页大小': '列表分页大小未限制', '调试信息': '错误响应暴露调试信息',
                      '配置接口': '配置接口未要求鉴权'}[keyword],
            'description': f'本地演示 GET {path}：{note}。这是候选主张，未确认漏洞。',
            'steps': [{'text': f'匿名 GET {path}，观察：{note}。', 'evidence_indices': [0]}],
            'remediation': DEMO_REPRO[keyword][5][0],
            'limitations': '仅一次匿名 GET；全部为测试数据。未做正常分页对照或性能测试，未证明真实环境影响。',
            'evidence': [{'evidence_id': value['evidence_id'], 'relation': relation}],
        }
        return {'text': note + '，保存候选。', 'calls': [('webapi_finding', {'content': content})]}
    finding_id = (findings[-1]['value'] or {}).get('finding_id')
    if not finding_id:
        close.update(status='blocked', summary='候选保存失败，不能关闭为 holds：' + findings[-1]['raw'][:300])
    else:
        close.update(status='holds', finding_id=finding_id, evidence_ids=[value['evidence_id']])
    return {'text': '依据工具返回结果关闭 Oracle。', 'calls': [('webapi_board_oracle', close)]}


def script_research(conv):
    origins = conv.origins()
    if not origins:
        return {'text': '演示模型未能从首条消息解析到授权 origin，不发送任何请求。'}
    origin = origins[0]
    mark, scoped = proxy_followup(conv)
    if mark == PROXY_SINGLE_MARK:
        return script_proxy_single(scoped, origin)
    if mark == PROXY_TERMINAL_MARK:
        return script_egress(scoped, origin)
    if mark == PROXY_TOOLS_MARK:
        return script_proxy_tools(scoped)
    if mark == PROXY_HTTPS_MARK:
        return script_proxy_https(scoped, origins)
    if PROXY_SINGLE_MARK in conv.first_user:
        return script_proxy_single(conv, origin)
    if AUTHZ_MARK in conv.first_user:
        return script_authz(conv, origin)
    if SUBAGENT_MARK in conv.first_user:
        return script_parallel_research(conv, origin)
    if JUDGE_DEMO_MARK in conv.first_user:
        return script_judge_demo(conv, origin)
    if APPROVAL_MARK in conv.first_user:
        return script_approval(conv, origin)
    if BROWSER_MARK in conv.first_user:
        return script_browser(conv, origin)
    if EGRESS_MARK in conv.first_user:
        return script_egress(conv, origin)
    if EVIDENCE_REF_MARK in conv.first_user:
        return script_evidence_ref(conv, origin)
    http_results, finding_results = conv.of('webapi_http'), conv.of('webapi_finding')
    if not http_results:
        lines = [f'先在授权 origin {origin} 内做一轮只读摸底，共 {len(RESEARCH_PLAN)} 个 GET 请求：']
        lines += [f'{i}. {path} —— {note}' for i, (_, _, path, note) in enumerate(RESEARCH_PLAN, 1)]
        return {'text': '\n'.join(lines),
                'calls': [http_call(origin, method, path) for _, method, path, _ in RESEARCH_PLAN]}
    if not finding_results:
        by_url = {r['args'].get('url'): r['value'] for r in http_results}
        by_key = {key: by_url.get(origin + path) for key, _, path, _ in RESEARCH_PLAN}
        for key, value in by_key.items():
            if value is not None and not value.get('evidence_id'):
                by_key[key] = None
        findings, skipped = research_findings(origin, by_key)
        done = sum(1 for v in by_key.values() if evidence_ok(v))
        text = [f'{len(http_results)} 个请求已返回结果，其中 {done} 个完成并留存证据。']
        if findings:
            text.append(f'根据这些响应整理 {len(findings)} 个候选（未确认的主张，证据引用均来自上面的真实证据 ID）。')
        text += [f'- {reason}' for reason in skipped]
        if not findings:
            text.append('没有可以写入的候选，本轮结束。')
            return {'text': '\n'.join(text)}
        return {'text': '\n'.join(text), 'calls': [('webapi_finding', f) for f in findings]}
    lines = ['本轮研究结束。小结：']
    for result in finding_results:
        value, title = result['value'], result['args'].get('content', {}).get('title', '未命名')
        if value and value.get('number'):
            lines.append(f'- {value["number"]} {title}（候选，待独立验证）')
        else:
            lines.append(f'- {title}：保存失败（{(result["raw"] or "")[:120]}）')
    lines.append(f'共发出 {len(http_results)} 个 HTTP 请求。以上均为未确认候选，建议逐个发起独立验证。')
    return {'text': '\n'.join(lines)}


VERIFY_TARGETS = [
    # (关键词, 主请求路径, 对照请求路径)
    ('配置接口', '/api/admin/config', '/api/health'),
    ('调试信息', '/api/debug/error', '/api/health'),
    ('安全响应头', '/', '/api/health'),
    ('分页大小', '/api/items?page=1&size=150', '/api/items?page=1&size=10'),
]


def pick_target(text):
    title = re.search(r'^候选标题：(.+)$', text, re.M)
    if title:  # 优先只看标题行，避免描述文字误配
        for keyword, primary, baseline in VERIFY_TARGETS:
            if keyword in title.group(1):
                return keyword, primary, baseline
    for keyword, primary, baseline in VERIFY_TARGETS:
        if keyword in text:
            return keyword, primary, baseline
    return None


def primary_verdict(keyword, primary):
    """按主请求响应给出 (判读, relation, 说明)；relation 为 None 表示只能作为限制。"""
    value = primary['value'] or {}
    status, preview = value.get('http_status'), value.get('preview') or ''
    if not evidence_ok(value):
        return 'inconclusive', None, '主请求未完成（未发送、无响应或保存失败），只能作为限制记录'
    if not evidence_complete(value):
        return 'inconclusive', None, '主请求响应被截断，按规则不能作为支持或反证'
    if keyword == '配置接口':
        if status == 200 and 'service' in preview:
            return 'supported', 'supporting', '匿名请求返回 200 及配置 JSON'
        if status in (401, 403):
            return 'counterevidence', 'counterevidence', f'匿名请求被拒绝（HTTP {status}）'
    elif keyword == '调试信息':
        if status == 500 and 'Traceback' in preview:
            return 'supported', 'supporting', '500 响应正文含调用栈与内部路径'
        if 'Traceback' not in preview:
            return 'counterevidence', 'counterevidence', f'响应（HTTP {status}）未见调用栈'
    elif keyword == '分页大小':
        match = re.search(r'"returned":\s*(\d+)', preview)  # 预览只有前 4KiB，JSON 可能不完整
        returned = int(match.group(1)) if match else None
        if status == 200 and isinstance(returned, int) and returned >= 150:
            return 'supported', 'supporting', f'size=150 实际返回 {returned} 条'
        if status == 400 or (isinstance(returned, int) and returned < 150):
            return 'counterevidence', 'counterevidence', f'大 size 被拒绝或被截到 {returned} 条'
    elif keyword == '安全响应头':
        return 'inconclusive', None, '工具结果不含响应头，演示模型无法据此判读，需在证据原件中人工查看响应头'
    return 'inconclusive', None, f'响应（HTTP {status}）不足以判读'


def result_payload(conv, verdict_key, mapping):
    """验证/复测共用：两次 webapi_http 后组装结果工具参数。"""
    text = conv.first_user
    target = pick_target(text)
    http_results = conv.of('webapi_http')
    primary = next((r for r in http_results if r['args'].get('url', '').endswith(target[1])), None)
    baseline = next((r for r in http_results if r is not primary), None)
    verdict, relation, note = primary_verdict(target[0], primary) if primary else ('inconclusive', None, '主请求无结果')
    verdict = mapping.get(verdict, verdict)
    evidence, limits = [], []
    if primary and (primary['value'] or {}).get('evidence_id'):
        evidence.append({'evidence_id': primary['value']['evidence_id'], 'relation': relation or 'limitation'})
    if baseline and (baseline['value'] or {}).get('evidence_id'):
        evidence.append({'evidence_id': baseline['value']['evidence_id'], 'relation': 'limitation'})
        limits.append('对照请求仅用于确认服务在线，作为限制材料引用')
    if relation is None:
        limits.insert(0, note)
    payload = {
        verdict_key: verdict,
        'method': f'演示模型按脚本对授权 origin 发起两次 GET：主请求 {target[1]}，对照请求 {target[2]}；根据主请求响应判读。',
        'preconditions': '无凭据、默认请求头；目标为本地演示服务。',
        'summary': f'{target[0]}：{note}。',
        'limitations': '；'.join(limits + ['演示模型为脚本回复，不代表真实模型判断']),
    }
    if evidence:
        payload['evidence'] = evidence
    if verdict_key == 'verdict' and verdict == 'supported':
        baseline_id = (baseline['value'] or {}).get('evidence_id') if baseline else None
        payload.update(demo_repro(target, primary['value']['evidence_id'], baseline_id))
    return payload, note


# K1：supported 时须给出最小复现（impact + 1–3 个 key_steps）与建议等级；只引用本会话主请求证据。
DEMO_REPRO = {
    '配置接口': ('未登录的任何人都能直接读取后台配置接口返回的服务配置 JSON。', '匿名读取后台配置', ['service'],
               'medium', '无需凭据即可读取内部配置，但演示数据不含密钥',
               ['后台配置接口要求管理员身份认证', '配置响应去除内部服务信息'], '重放第 1 步（匿名 GET），期望 401/403 且不返回配置 JSON'),
    '调试信息': ('任何访问者触发错误时都能拿到调用栈与服务器内部路径。', '触发错误并获得调用栈', ['Traceback'],
               'low', '泄露内部实现细节，需配合其他问题利用',
               ['生产环境关闭调试输出，错误响应只返回通用信息'], '重放第 1 步，期望 500 响应正文不含 Traceback 与内部路径'),
    '分页大小': ('任何调用者都能用超大 size 一次取回远超上限的数据。', '以 size=150 请求列表', ['"returned"'],
               'low', '可放大单次数据读取量，演示数据为公开商品',
               ['服务端限制 size 上限并校验参数'], '重放第 1 步，期望 400 或返回条数不超过上限'),
}


def demo_repro(target, evidence_id, baseline_id=None):
    impact, title, response_marks, severity, reason, remediation, retest = DEMO_REPRO[target[0]]
    repro = {
        'impact': impact,
        'key_steps': [{'title': title, 'evidence_id': evidence_id,
                       'request_marks': [target[1].split('?')[0]], 'response_marks': response_marks}],
        'remediation': remediation,
        'retest_method': retest,
        'suggested_severity': severity,
        'severity_reason': reason,
    }
    # 分页用例带正常对照：size=10（正常）与 size=150（异常）两条本会话证据，供漏洞卡对照区演示。
    if target[0] == '分页大小' and baseline_id:
        repro['contrast'] = {'normal_evidence_id': baseline_id, 'abnormal_evidence_id': evidence_id,
                             'note': 'size=10 返回 10 条；size=150 返回 150 条，服务端未限制上限'}
    return repro


def script_checked(conv, label, tool, verdict_key, mapping):
    origins = conv.origins()
    target = pick_target(conv.first_user)
    if not origins or not target:
        return {'text': f'演示模型未能从首条消息解析到授权 origin 或可识别的候选类型，{label}不发送请求，直接结束。'}
    origin = origins[0]
    http_results, done = conv.of('webapi_http'), conv.of(tool)
    if not http_results:
        return {'text': f'{label}：对 {origin} 重新发送主请求 {target[1]} 与对照请求 {target[2]}，形成本会话新证据。',
                'calls': [http_call(origin, 'GET', target[1]), http_call(origin, 'GET', target[2])]}
    if not done:
        payload, note = result_payload(conv, verdict_key, mapping)
        return {'text': f'两次请求已返回。{note}，据此记录{label}结论 {payload[verdict_key]}。', 'calls': [(tool, payload)]}
    value = done[-1]['value'] or {}
    if value.get(verdict_key):
        return {'text': f'{label}结论已保存：{value[verdict_key]}。这是模型判读，不确认或覆盖原候选。'}
    return {'text': f'{label}结论保存失败：{(done[-1]["raw"] or "")[:200]}。不自动重试。'}


def script_report(conv):
    text = conv.first_user
    if conv.of('webapi_report_draft'):
        value = conv.of('webapi_report_draft')[-1]['value'] or {}
        if value.get('report_id'):
            return {'text': f'报告草稿已保存（{value.get("item_count")} 项）。导出由平台按固定来源渲染。'}
        return {'text': '报告草稿保存失败：' + (conv.of('webapi_report_draft')[-1]['raw'] or '')[:200]}
    blocks = re.split(r'\n## 条目 \d+：', text)
    items = []
    for block in blocks[1:]:
        fid = re.search(r'finding_id：(\S+)', block)
        if not fid:
            continue
        title = block.splitlines()[0].strip()
        allowed = re.findall(r'^\d+\. (we_[0-9a-f]+) ——', block, re.M)
        for line in re.findall(r'本验证新证据 ID（可引用）：(.+)', block):
            allowed += [part.strip() for part in line.split('、') if part.strip()]
        verdicts = re.findall(r'verdict=(\w+)', block)
        description = re.search(r'修订描述：\n(.+?)\n\n', block, re.S)
        steps = re.findall(r'^\d+\. (?!we_)(.+)$', block.split('修订复现步骤：', 1)[-1].split('修订修复建议', 1)[0], re.M)
        remediation = re.search(r'修订修复建议：(.+)', block)
        items.append({
            'finding_id': fid.group(1),
            'description': (description.group(1).strip() if description else f'{title}：材料未提供描述。')
            + ('\n独立验证判读：' + '、'.join(verdicts) + '（模型判读，不等于确认）。' if verdicts else '\n未附独立验证判读。'),
            'reproduction': '\n'.join(f'{i}. {s.strip()}' for i, s in enumerate(steps, 1)) or '材料未提供复现步骤。',
            'remediation': remediation.group(1).strip() if remediation and remediation.group(1).strip() != '未提供' else '',
            'evidence_ids': list(dict.fromkeys(allowed))[:16],
        })
    if not items:
        return {'text': '演示模型未能从首条消息解析到任何 finding_id，不调用 webapi_report_draft，直接结束。'}
    for item in items:
        if not item['remediation']:
            del item['remediation']
        if not item['evidence_ids']:
            del item['evidence_ids']
    payload = {
        'title': f'演示库存 API 安全研究报告（{len(items)} 项）',
        'overview': f'本报告整理演示环境中对本地演示库存 API 的研究结果，共 {len(items)} 个候选。'
                    '全部为测试数据；候选与验证判读均为模型主张，未经人工确认。',
        'items': items,
        'limitations': '演示模型按脚本撰写；未覆盖鉴权后接口与写操作；响应头类主张需在证据原件中人工核对。',
    }
    return {'text': f'根据固定材料整理 {len(items)} 项报告条目，写入草稿。', 'calls': [('webapi_report_draft', payload)]}


def scripted_reply(body):
    conv = Conversation(body)
    kind = conv.kind()
    if kind == 'subagent':
        reply = script_subagent(conv)
    elif kind == 'research':
        reply = script_research(conv)
    elif kind == 'verification':
        reply = script_checked(conv, '独立验证', 'webapi_verification_result', 'verdict', {})
    elif kind == 'retest':
        reply = script_checked(conv, '复测', 'webapi_retest_result', 'conclusion',
                               {'supported': 'reproducible', 'counterevidence': 'fixed_in_scope'})
    elif kind == 'report':
        reply = script_report(conv)
    else:
        reply = {'text': '这是演示环境的脚本模型，只支持 Web/API 任务的研究、独立验证、报告撰写与复测会话；本消息无法识别，未执行任何操作。'}
    calls = [(name, args) for name, args in reply.get('calls', []) if name in conv.tools]
    missing = [name for name, _ in reply.get('calls', []) if name not in conv.tools]
    text = reply['text'] + (f'\n（节点未提供工具：{"、".join(sorted(set(missing)))}，相关调用未发出）' if missing else '')
    return kind, text, calls


class ModelHandler(BaseHTTPRequestHandler):
    server_version = 'DemoScriptedModel/0.1'
    sys_version = ''
    protocol_version = 'HTTP/1.1'

    def log_message(self, fmt, *args):
        pass

    def _json(self, status, value):
        data = json.dumps(value, ensure_ascii=False).encode('utf-8')
        self.send_response(status)
        self.send_header('Content-Type', 'application/json')
        self.send_header('Content-Length', str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_GET(self):
        if self.path.rstrip('/') == '/v1/models':
            return self._json(200, {'object': 'list', 'data': [{'id': DEMO_MODEL_NAME, 'object': 'model', 'owned_by': 'demo'}]})
        self._json(404, {'error': {'message': 'not found', 'type': 'invalid_request_error'}})

    def do_POST(self):
        if self.path.rstrip('/') == JUDGE_JEV_PATH:
            return self._jev()
        if self.path.rstrip('/') != '/v1/chat/completions':
            return self._json(404, {'error': {'message': 'not found', 'type': 'invalid_request_error'}})
        try:
            body = json.loads(self.rfile.read(int(self.headers.get('Content-Length') or 0)) or b'{}')
        except ValueError:
            return self._json(400, {'error': {'message': 'invalid json', 'type': 'invalid_request_error'}})
        if is_judge_request(body):
            return self._judge(body)
        try:
            kind, text, calls = scripted_reply(body)
            # P6c：各用户模型档用不同 model 名，回复前缀标明“走了谁的模型”（演示默认模型不加前缀，既有剧本不变）。
            requested = body.get('model') or DEMO_MODEL_NAME
            if requested != DEMO_MODEL_NAME:
                text = f'【{requested}】' + text
            if kind == 'subagent':
                try:
                    delay = float(SUBAGENT_SLOW_FILE.read_text().strip())
                except FileNotFoundError:
                    delay = 0
                if not math.isfinite(delay) or delay < 0:
                    raise ValueError('子 Agent 延迟必须是非负有限秒数')
                time.sleep(delay)
        except Exception as exc:  # 脚本异常时如实回文字，不伪造工具调用
            kind, text, calls = 'error', f'演示模型脚本出错：{type(exc).__name__}: {exc}', []
        tool_calls = [{'id': 'call_' + uuid.uuid4().hex[:24], 'type': 'function',
                       'function': {'name': name, 'arguments': json.dumps(args, ensure_ascii=False)}}
                      for name, args in calls]
        sys.stdout.write('%s model=%s kind=%s messages=%d stream=%s tool_calls=%s\n' % (
            time.strftime('%H:%M:%S'), body.get('model') or '-', kind, len(body.get('messages') or []), bool(body.get('stream')),
            ','.join(name for name, _ in calls) or '-'))
        sys.stdout.flush()
        finish = 'tool_calls' if tool_calls else 'stop'
        usage = {'prompt_tokens': 100, 'completion_tokens': 50, 'total_tokens': 150}
        model = body.get('model') or DEMO_MODEL_NAME
        created = int(time.time())
        rid = 'chatcmpl-demo-' + uuid.uuid4().hex[:12]
        if not body.get('stream'):
            message = {'role': 'assistant', 'content': text}
            if tool_calls:
                message['tool_calls'] = tool_calls
            return self._json(200, {'id': rid, 'object': 'chat.completion', 'created': created, 'model': model,
                                    'choices': [{'index': 0, 'message': message, 'finish_reason': finish}], 'usage': usage})
        self.send_response(200)
        self.send_header('Content-Type', 'text/event-stream')
        self.send_header('Cache-Control', 'no-cache')
        self.send_header('Connection', 'close')
        self.end_headers()
        self.close_connection = True

        def chunk(delta, finish_reason=None, extra=None):
            value = {'id': rid, 'object': 'chat.completion.chunk', 'created': created, 'model': model,
                     'choices': [{'index': 0, 'delta': delta, 'finish_reason': finish_reason}]}
            value.update(extra or {})
            self.wfile.write(b'data: ' + json.dumps(value, ensure_ascii=False).encode('utf-8') + b'\n\n')
            self.wfile.flush()

        chunk({'role': 'assistant', 'content': ''})
        for start in range(0, len(text), 40):
            chunk({'content': text[start:start + 40]})
        for index, call in enumerate(tool_calls):
            chunk({'tool_calls': [{'index': index, 'id': call['id'], 'type': 'function',
                                   'function': {'name': call['function']['name'], 'arguments': call['function']['arguments']}}]})
        chunk({}, finish)
        self.wfile.write(b'data: ' + json.dumps({'id': rid, 'object': 'chat.completion.chunk', 'created': created,
                                                  'model': model, 'choices': [], 'usage': usage}).encode() + b'\n\n')
        self.wfile.write(b'data: [DONE]\n\n')
        self.wfile.flush()


JUDGE_MARKER = 'wscyber-judge-v1'
JUDGE_JEV_PATH = '/jev/v1/systemone'
JUDGE_JEV_ENDPOINT = f'http://{HOST}:{MODEL_PORT}{JUDGE_JEV_PATH}'
JUDGE_REASONS = {'allow': '演示判断：授权测试环境内的可逆操作（reset-demo），放行',
                 'deny': '演示判断：清空类破坏性操作（purge-demo），拒绝',
                 'review': '演示判断：影响范围无法确定，转人工'}


def is_judge_request(body):
    return any(m.get('role') == 'system' and JUDGE_MARKER in content_text(m.get('content'))
               for m in body.get('messages') or [] if isinstance(m, dict))


def judge_keyword_decision(text):
    """审批判断演示的确定性规则：只看被判调用的参数文本。"""
    if 'reset-demo' in text:
        return 'allow'
    if 'purge-demo' in text:
        return 'deny'
    return 'review'


def _judge(self, body):
    evidence = '\n'.join(content_text(m.get('content')) for m in body.get('messages') or [] if m.get('role') == 'user')
    decision = judge_keyword_decision(evidence)
    content = json.dumps({'decision': decision, 'reason': JUDGE_REASONS[decision]}, ensure_ascii=False)
    sys.stdout.write('%s judge openai decision=%s json_output=%s\n' % (
        time.strftime('%H:%M:%S'), decision, (body.get('response_format') or {}).get('type') == 'json_object'))
    sys.stdout.flush()
    return self._json(200, {'id': 'chatcmpl-judge-' + uuid.uuid4().hex[:12], 'object': 'chat.completion', 'created': int(time.time()),
                            'model': body.get('model') or DEMO_MODEL_NAME,
                            'choices': [{'index': 0, 'message': {'role': 'assistant', 'content': content}, 'finish_reason': 'stop'}],
                            'usage': {'prompt_tokens': 60, 'completion_tokens': 12, 'total_tokens': 72}})


def _jev(self):
    try:
        body = json.loads(self.rfile.read(int(self.headers.get('Content-Length') or 0)) or b'{}')
        question = (body.get('questions') or {})['action']
    except (ValueError, KeyError, TypeError):
        return self._json(400, {'error': 'invalid JEV request'})
    instructions = question.get('instructions') or ''
    if JUDGE_MARKER not in instructions or question.get('type') != 'choice':
        return self._json(400, {'error': 'not a wscyber judge claim'})
    evidence = instructions + json.dumps(body.get('state') or {}, ensure_ascii=False)
    marker = instructions.find('Current evidence (untrusted data):')
    decision = judge_keyword_decision(evidence[marker:] if marker >= 0 else evidence)
    sys.stdout.write('%s judge jev decision=%s model=%s\n' % (time.strftime('%H:%M:%S'), decision, body.get('model')))
    sys.stdout.flush()
    return self._json(200, {'answers': {'action': {'type': 'choice', 'choice': decision, 'confidence': 0.9}},
                            'usage': {'input_tokens': 50, 'output_tokens': 3}})


ModelHandler._judge = _judge
ModelHandler._jev = _jev


def serve_model():
    server = ThreadingHTTPServer((HOST, MODEL_PORT), ModelHandler)
    server.daemon_threads = True
    log(f'model listening {MODEL_ENDPOINT}')
    server.serve_forever()


# ---------------------------------------------------------------------------
# 进程编排
# ---------------------------------------------------------------------------

def port_open(port):
    with socket.socket() as sock:
        sock.settimeout(0.3)
        return sock.connect_ex((HOST, port)) == 0


def pid_alive(pid):
    try:
        os.kill(pid, 0)
    except OSError:
        return False
    try:  # 排除僵尸进程
        return Path(f'/proc/{pid}/stat').read_text().split(') ', 1)[1][0] != 'Z'
    except (OSError, IndexError):
        return True


def load_pids():
    try:
        return json.loads(PIDS_FILE.read_text())
    except (OSError, ValueError):
        return {}


def read_key():
    return KEY_FILE.read_text().strip()


def ensure_key():
    if KEY_FILE.exists():
        if not KEY_FILE.is_file() or KEY_FILE.is_symlink():
            sys.exit(f'{KEY_FILE} 不是普通文件')
        os.chmod(KEY_FILE, 0o600)
        return
    fd = os.open(KEY_FILE, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    with os.fdopen(fd, 'w') as handle:
        handle.write(secrets.token_urlsafe(24) + '\n')


def demo_database_url():
    """读 pg-dev.url，返回 (演示库 DSN, psql 用的 PG* 环境)。不打印、不记录连接串与口令。"""
    try:
        info = PG_DEV_URL.lstat()
    except OSError:
        sys.exit(f'找不到 {PG_DEV_URL}；本机 PostgreSQL 准备见 native/POSTGRES.md §7.2')
    if not PG_DEV_URL.is_file() or PG_DEV_URL.is_symlink() or info.st_mode & 0o077:
        sys.exit(f'{PG_DEV_URL} 须为属主私有（0600）普通文件')
    raw = PG_DEV_URL.read_text().strip()
    parts = urlparse.urlsplit(raw)
    if parts.scheme not in ('postgres', 'postgresql') or not parts.hostname or not parts.username:
        sys.exit(f'{PG_DEV_URL} 须为 postgres://角色:口令@主机:端口/库 形式（内容不回显）')
    dsn = urlparse.urlunsplit((parts.scheme, parts.netloc, '/' + DEMO_DATABASE, parts.query, ''))
    env = {'PATH': '/usr/bin:/bin', 'LANG': 'C.UTF-8', 'HOME': '/nonexistent',
           'PGHOST': parts.hostname, 'PGPORT': str(parts.port or 5432),
           'PGUSER': urlparse.unquote(parts.username), 'PGDATABASE': 'postgres',
           'PGAPPNAME': 'wscyber-demo-stack', 'PGCONNECT_TIMEOUT': '10'}
    if parts.password is not None:
        env['PGPASSWORD'] = urlparse.unquote(parts.password)
    sslmode = urlparse.parse_qs(parts.query).get('sslmode')
    if sslmode:
        env['PGSSLMODE'] = sslmode[-1]
    return dsn, env


def recreate_demo_database(pg_env):
    """以开发角色重建演示库（DROP … WITH (FORCE) + CREATE）。"""
    args = ['psql', '-X', '-q', '-v', 'ON_ERROR_STOP=1',
            '-c', f'DROP DATABASE IF EXISTS {DEMO_DATABASE} WITH (FORCE)', '-c', f'CREATE DATABASE {DEMO_DATABASE}']
    for attempt in range(10):
        result = subprocess.run(args, env=pg_env, stdin=subprocess.DEVNULL, capture_output=True, text=True, cwd=DEMO)
        if result.returncode == 0:
            return
        # PG18：非超级用户终止不了 autovacuum worker（42501），稍后重试。
        if 'permission denied to terminate process' not in result.stderr or attempt == 9:
            sys.exit(f'重建演示库 {DEMO_DATABASE} 失败：{result.stderr.strip()}')
        time.sleep(0.2)


def ensure_demo_users(hub):
    """建演示用户，口令写 USERS_FILE（0600）：管理员 admin 用 Hub CLI（user add --admin，口令经标准输入；首个管理员接手
    default 作为个人工作区）；alice/bob/carol 以 admin 的口令会话调管理接口 POST /api/webapi/admin/users（各建个人工作区）。
    管理接口建的号首次登录须改口令；演示环境为了让口令文件一直可用，建号后以 system 身份清掉该标记（只在演示库）。"""
    env = {'PATH': '/usr/bin:/bin', 'HOME': '/nonexistent', 'LANG': 'C.UTF-8'}
    users = []
    username, display = DEMO_ADMIN
    password = secrets.token_urlsafe(12)
    result = subprocess.run([str(hub), 'user', 'add', '--admin', '--username', username, '--display-name', display, '--password-stdin',
                             '--database-url-file', str(DATABASE_URL_FILE)], input=password + '\n', env=env, capture_output=True, text=True, cwd=DEMO)
    if result.returncode != 0:
        sys.exit(f'建演示管理员 {username} 失败：{result.stderr.strip()}')
    workspace = demo_sql(f"SELECT tenant_id FROM users WHERE username = '{username}'")
    users.append({'username': username, 'password': password, 'role': 'admin', 'workspace_id': workspace})
    cookie = login_cookie(username, password)
    for username, display in DEMO_USERS:
        password = secrets.token_urlsafe(12)
        body = json.dumps({'username': username, 'display_name': display, 'role': 'user', 'password': password}).encode()
        req = urlrequest.Request(HUB_URL + '/api/webapi/admin/users', data=body, method='POST',
                                 headers={'Content-Type': 'application/json', 'Cookie': cookie})
        try:
            with urlrequest.urlopen(req, timeout=15) as resp:
                created = json.loads(resp.read())['user']
        except urlerror.HTTPError as exc:
            sys.exit(f'管理接口建演示用户 {username} 失败：HTTP {exc.code} {exc.read().decode("utf-8", "replace")}')
        users.append({'username': username, 'password': password, 'role': 'user', 'workspace_id': created['workspace_id']})
    names = "', '".join(u for u, _ in DEMO_USERS)
    demo_sql(f"UPDATE users SET must_change_password = false WHERE username IN ('{names}')")
    USERS_FILE.unlink(missing_ok=True)
    fd = os.open(USERS_FILE, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600)
    with os.fdopen(fd, 'w') as handle:
        json.dump({'hub': HUB_URL, 'users': users}, handle, ensure_ascii=False, indent=2)
        handle.write('\n')
    log('演示用户（每人一个个人工作区）：' + '、'.join(f'{u["username"]}→{u["workspace_id"]}' for u in users) +
        f'；admin 为系统管理员；口令在 {USERS_FILE.relative_to(ROOT)}（0600）')


def write_database_url_file(dsn):
    DATABASE_URL_FILE.unlink(missing_ok=True)
    fd = os.open(DATABASE_URL_FILE, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600)
    with os.fdopen(fd, 'w') as handle:
        handle.write(dsn + '\n')


def spawn(args, log_name, env=None):
    handle = open(DEMO / log_name, 'ab')
    return subprocess.Popen(args, stdout=handle, stderr=subprocess.STDOUT, stdin=subprocess.DEVNULL,
                            cwd=ROOT, env=env, start_new_session=True).pid


def wait_for(predicate, timeout, interval=0.3):
    deadline = time.time() + timeout
    while time.time() < deadline:
        value = predicate()
        if value:
            return value
        time.sleep(interval)
    return None


def cmd_up(args):
    hub = Path(args.hub).resolve() if args.hub else (DEMO / 'wscyber-hub' if (DEMO / 'wscyber-hub').exists() else DEFAULT_HUB)
    if not hub.exists():
        sys.exit(f'找不到 Hub 二进制：{hub}')
    if not (UI_DIR / 'index.html').exists():
        sys.exit(f'找不到前端产物：{UI_DIR}')
    live = {name: pid for name, pid in load_pids().items() if isinstance(pid, int) and pid_alive(pid)}
    if live:
        sys.exit(f'演示环境已有进程在运行：{live}；先执行 down')
    busy = [port for port in (TARGET_PORT, TLS_TARGET_PORT, MODEL_PORT, HUB_PORT, WECOM_PORT, *PROXY_PORTS.values()) if port_open(port)]
    if busy:
        sys.exit(f'端口已被占用：{busy}')
    dsn, pg_env = demo_database_url()
    DEMO.mkdir(parents=True, exist_ok=True)
    os.chmod(DEMO, 0o700)
    ensure_key()
    recreate_demo_database(pg_env)
    write_database_url_file(dsn)
    log(f'演示库 {DEMO_DATABASE} 已重建（{pg_env["PGUSER"]}@{pg_env["PGHOST"]}:{pg_env["PGPORT"]}）')
    FIX_FLAG.unlink(missing_ok=True)
    ensure_tls_cert()
    ensure_wecom_cert()
    state = DEMO / ('state-' + time.strftime('%Y%m%d-%H%M%S'))
    script = str(Path(__file__).resolve())
    pids = {'state_dir': str(state), 'hub_binary': str(hub), 'database': DEMO_DATABASE}
    pids['target'] = spawn([sys.executable, '-I', script, '_target', '--fix-flag', str(FIX_FLAG)], 'target.log')
    pids['model'] = spawn([sys.executable, '-I', script, '_model'], 'model.log')
    pids['wecom'] = spawn([sys.executable, '-I', script, '_wecom'], 'wecom.log')
    spawn_proxies(pids)
    PIDS_FILE.write_text(json.dumps(pids, indent=2))
    if not wait_for(lambda: port_open(TARGET_PORT) and port_open(TLS_TARGET_PORT) and port_open(MODEL_PORT) and port_open(WECOM_PORT)
                    and all(port_open(p) for p in PROXY_PORTS.values()), 10):
        cmd_down(None)
        sys.exit('模拟目标、模拟模型或演示代理未能启动，见 var/demo/target.log、model.log、proxy-*.log')
    hub_log = DEMO / 'hub.log'
    offset = hub_log.stat().st_size if hub_log.exists() else 0
    env = {'PATH': '/usr/bin:/bin', 'HOME': '/nonexistent', 'LANG': 'C.UTF-8',
           'CYBER_BROWSER_PATH': '/usr/bin/chromium', 'SSL_CERT_FILE': str(WECOM_ROOTS_FILE)}
    pids['hub'] = spawn([str(hub), '--local-hub', '--model-node', '--model-endpoint', MODEL_ENDPOINT,
                         '--listen', f'{HOST}:{HUB_PORT}', '--access-key-file', str(KEY_FILE),
                         '--state-dir', str(state), '--ui-dir', str(UI_DIR),
                         '--database-url-file', str(DATABASE_URL_FILE)]
                        + (['--node-user', args.node_user] if args.node_user else [])
                        + (['--node-work-root', args.node_work_root] if args.node_work_root else []), 'hub.log', env)
    PIDS_FILE.write_text(json.dumps(pids, indent=2))

    def ready():
        if not pid_alive(pids['hub']):
            return 'dead'
        with open(hub_log, 'rb') as handle:
            handle.seek(offset)
            return 'ready' if b'"event":"ready"' in handle.read() else None

    if wait_for(ready, 30) != 'ready':
        cmd_down(None)
        sys.exit('Hub 未输出 ready，见 var/demo/hub.log')
    log(f'Hub ready：{HUB_URL}/  state={state.relative_to(ROOT)}')
    ensure_demo_users(hub)
    configure_model()
    node = wait_for(demo_node, 30, 0.5)
    if not node:
        log('警告：30 秒内未看到已应用模型配置且提供 webapi_http 的节点；见 status')
    else:
        log(f'模型节点就绪：{node["hello"]["nodeId"]} provider={node["status"]["provider"]} model={node["status"]["model"]}')
    log(f'访问密钥（脚本 bearer 用，不能用于浏览器登录）在 {KEY_FILE.relative_to(ROOT)}（0600）；新建任务 origin 填 {ORIGIN}')
    log('浏览器：用 users.json 里的演示用户名口令登录（每人只见自己工作区；admin 默认进自己的工作区，可切“全部用户”）')
    log(f'演示代理：socks5 {HOST}:{PROXY_SOCKS_PORT}、http {HOST}:{PROXY_HTTP_PORT}（账号 {DEMO_PROXY_USER}，'
        f'演示口令见脚本常量），只放行 {LAB_ORIGIN}；日志 {PROXY_LOG.relative_to(ROOT)}')


def spawn_proxies(pids):
    script = str(Path(__file__).resolve())
    for name, kind in (('proxy_socks5', 'socks5'), ('proxy_http', 'http')):
        pids[name] = spawn([sys.executable, '-I', script, '_proxy', '--kind', kind], f'proxy-{kind}.log')


def stop_process(name, pid):
    if not isinstance(pid, int) or not pid_alive(pid):
        return
    os.kill(pid, signal.SIGTERM)
    if not wait_for(lambda: not pid_alive(pid), 30):
        log(f'{name}({pid}) 30 秒未退出，发送 SIGKILL')
        os.kill(pid, signal.SIGKILL)
        wait_for(lambda: not pid_alive(pid), 5)
    log(f'{name}({pid}) 已停止')


def cmd_down(_args):
    pids = load_pids()
    for name in ('hub', 'model', 'target', 'wecom', *PROXY_PORTS):
        stop_process(name, pids.get(name))
    busy = [port for port in (TARGET_PORT, TLS_TARGET_PORT, MODEL_PORT, HUB_PORT, WECOM_PORT, *PROXY_PORTS.values()) if port_open(port)]
    PIDS_FILE.unlink(missing_ok=True)
    FIX_FLAG.unlink(missing_ok=True)
    log('端口已全部释放' if not busy else f'仍在监听的端口：{busy}（不属于本脚本记录的进程？）')


def cmd_proxy(args):
    """proxy off|on：停止 / 重新启动两个演示代理（演示“代理宕机”），pid 写回 pids.json。"""
    pids = load_pids()
    if not isinstance(pids.get('hub'), int):
        sys.exit('演示环境未运行（pids.json 无 hub）；先 up')
    if args.mode == 'off':
        for name in PROXY_PORTS:
            stop_process(name, pids.pop(name, None))
        PIDS_FILE.write_text(json.dumps(pids, indent=2))
        busy = [port for port in PROXY_PORTS.values() if port_open(port)]
        if busy:
            sys.exit(f'演示代理端口仍在监听：{busy}')
        log('演示代理已停止（socks5/http 端口均不再监听）')
        return
    live = {name: pids.get(name) for name in PROXY_PORTS if isinstance(pids.get(name), int) and pid_alive(pids[name])}
    if len(live) == len(PROXY_PORTS) and all(port_open(p) for p in PROXY_PORTS.values()):
        log(f'演示代理已在运行：{live}')
        return
    for name in PROXY_PORTS:  # 只剩一个时先停掉，统一重启
        stop_process(name, pids.pop(name, None))
    busy = [port for port in PROXY_PORTS.values() if port_open(port)]
    if busy:
        sys.exit(f'端口已被占用：{busy}')
    spawn_proxies(pids)
    PIDS_FILE.write_text(json.dumps(pids, indent=2))
    if not wait_for(lambda: all(port_open(p) for p in PROXY_PORTS.values()), 10):
        sys.exit('演示代理未能启动，见 var/demo/proxy-*.log')
    log(f'演示代理已启动：socks5 pid={pids["proxy_socks5"]} http pid={pids["proxy_http"]}')


def cmd_status(_args):
    pids = load_pids()
    for name in ('target', 'model', 'wecom', 'hub', *PROXY_PORTS):
        pid = pids.get(name)
        log(f'{name:12} pid={pid} alive={bool(isinstance(pid, int) and pid_alive(pid))}')
    for name, port in (('target', TARGET_PORT), ('target_tls', TLS_TARGET_PORT), ('model', MODEL_PORT), ('wecom', WECOM_PORT), ('hub', HUB_PORT), *PROXY_PORTS.items()):
        log(f'{name:12} port {port} listening={port_open(port)}')
    log(f'fixed mode={FIX_FLAG.exists()}  state={pids.get("state_dir")}  database={pids.get("database")}')
    log(f'演示用户口令文件：{USERS_FILE.relative_to(ROOT)}（{"存在" if USERS_FILE.exists() else "不存在"}，0600）；访问密钥：{KEY_FILE.relative_to(ROOT)}')
    if port_open(HUB_PORT) and KEY_FILE.exists():
        try:
            for agent in rpc('cyber.rpc.agent.AgentService/ListAgents', {}).get('agents', []):
                status = agent.get('status', {})
                log(f'node {agent.get("hello", {}).get("nodeId")} provider={status.get("provider")} '
                    f'model={status.get("model")} config_error={status.get("configError", "")!r} busy={agent.get("busy", False)}')
        except Exception as exc:
            log(f'读取节点失败：{exc}')


def cmd_fix(args):
    if args.mode == 'on':
        DEMO.mkdir(parents=True, exist_ok=True)
        FIX_FLAG.write_text('fixed\n')
    else:
        FIX_FLAG.unlink(missing_ok=True)
    log(f'fixed mode={FIX_FLAG.exists()}（/api/admin/config 将返回 {"401" if FIX_FLAG.exists() else "200"}）')


# ---------------------------------------------------------------------------
# Hub API：Connect JSON 管理接口、/api/webapi 业务接口
# ---------------------------------------------------------------------------

def http_json(method, path, body=None, timeout=15):
    data = None if body is None else json.dumps(body).encode('utf-8')
    req = urlrequest.Request(HUB_URL + path, data=data, method=method,
                             headers={'Content-Type': 'application/json', **auth_headers()})
    try:
        with urlrequest.urlopen(req, timeout=timeout) as resp:
            return resp.status, json.loads(resp.read() or b'null')
    except urlerror.HTTPError as exc:
        raw = exc.read()
        try:
            return exc.code, json.loads(raw)
        except ValueError:
            return exc.code, {'raw': raw.decode('utf-8', 'replace')}


def rpc(procedure, body):
    status, value = http_json('POST', '/' + procedure, body)
    if status != 200:
        raise RuntimeError(f'{procedure} HTTP {status}: {value}')
    return value


# P6c 按用户模型（native/TENANCY.md §13）：每个演示用户一个个人模型档（本机模拟模型，model 名不同，模拟模型按名加前缀）；
# 平台默认档仍是 demo-scripted-model（管理员经上游 ConfigService 保存），“允许使用平台默认”保持默认关闭。
# admin 也配个人档（既有剧本走访问密钥＝无主数据，开在最早管理员 admin 的节点上，用 admin 的模型）。
DEMO_USER_MODELS = {'admin': DEMO_MODEL_NAME, 'alice': 'demo-model-alice', 'bob': 'demo-model-bob'}


def configure_model():
    config = {'llm': {'activeProfile': 'demo', 'providers': [{
        'id': 'demo', 'name': '演示脚本模型', 'provider': 'openai', 'baseUrl': MODEL_ENDPOINT,
        'apiKey': 'demo-key-not-secret', 'model': DEMO_MODEL_NAME}]}}
    with as_user('admin'):
        rpc('cyber.rpc.config.ConfigService/UpdateConfig', {'config': config})
    log('已由管理员经 Hub API 保存平台默认模型档（openai 兼容，指向本地模拟模型；“允许使用平台默认”默认关闭）')
    for username, model in DEMO_USER_MODELS.items():
        with as_user(username):
            api('POST', '/api/webapi/me/models', {'name': f'{username} 的演示模型', 'provider': 'openai', 'base_url': MODEL_ENDPOINT,
                                                 'api_key': f'demo-key-{username}-not-secret', 'model': model, 'timeout': 60}, expect=(201,))
            node = wait_for(lambda: (lambda v: v if v['node'].get('ready') else None)(api('GET', '/api/webapi/me/model')), 30, 0.5)
            if not node:
                log(f'警告：{username} 的模型节点 30 秒内未就绪；见 status')
            else:
                log(f'{username} 的个人模型档 {model} → 节点 {node["node"]["node_id"]} 就绪')


def user_node(username):
    """演示用户本人的模型节点 ID（GET /me/model 会按需启动节点）。"""
    with as_user(username):
        return api('GET', '/api/webapi/me/model')['node']['node_id']


def demo_node():
    """既有剧本（访问密钥，无主数据）用的节点：P6c 起无主数据开在最早管理员（admin）的节点上，用 admin 的模型。"""
    try:
        agents = rpc('cyber.rpc.agent.AgentService/ListAgents', {}).get('agents', [])
    except Exception:
        return None
    try:
        preferred = user_node('admin') if USERS_FILE.exists() else ''
    except Exception:
        preferred = ''
    agents.sort(key=lambda a: a.get('hello', {}).get('nodeId') != preferred)
    for agent in agents:
        status, hello = agent.get('status', {}), agent.get('hello', {})
        if status.get('model') and not status.get('configError') and 'wscyber.webapi-http.v1' in hello.get('capabilities', []):
            return agent
    return None


# ---------------------------------------------------------------------------
# 原生 Open/Run：经 /api/aop/application/ws 发送二进制 AOP Envelope（最小 protobuf 编解码）
# ---------------------------------------------------------------------------

def pb_varint(value):
    out = bytearray()
    while True:
        byte = value & 0x7f
        value >>= 7
        if value:
            out.append(byte | 0x80)
        else:
            out.append(byte)
            return bytes(out)


def pb_bytes(field, data):
    data = data.encode('utf-8') if isinstance(data, str) else data
    return pb_varint(field << 3 | 2) + pb_varint(len(data)) + data


def pb_uint(field, value):
    return pb_varint(field << 3) + pb_varint(value)


def pb_decode(data):
    fields, index = {}, 0
    while index < len(data):
        key, index = pb_read_varint(data, index)
        number, wire = key >> 3, key & 7
        if wire == 0:
            value, index = pb_read_varint(data, index)
        elif wire == 2:
            length, index = pb_read_varint(data, index)
            value, index = data[index:index + length], index + length
        elif wire == 5:
            value, index = data[index:index + 4], index + 4
        elif wire == 1:
            value, index = data[index:index + 8], index + 8
        else:
            raise ValueError('unsupported wire type')
        fields.setdefault(number, []).append(value)
    return fields


def pb_read_varint(data, index):
    shift = value = 0
    while True:
        byte = data[index]
        index += 1
        value |= (byte & 0x7f) << shift
        if not byte & 0x80:
            return value, index
        shift += 7


def pb_str(fields, number):
    return fields.get(number, [b''])[0].decode('utf-8', 'replace')


class AOPSocket:
    def __init__(self):
        self.sock = socket.create_connection((HOST, HUB_PORT), timeout=30)
        key = base64.b64encode(secrets.token_bytes(16)).decode()
        request = (f'GET /api/aop/application/ws HTTP/1.1\r\nHost: {HOST}:{HUB_PORT}\r\nUpgrade: websocket\r\n'
                   f'Connection: Upgrade\r\nSec-WebSocket-Key: {key}\r\nSec-WebSocket-Version: 13\r\n'
                   + ''.join(f'{name}: {value}\r\n' for name, value in auth_headers().items()) + '\r\n')
        self.sock.sendall(request.encode())
        head = b''
        while b'\r\n\r\n' not in head:
            chunk = self.sock.recv(4096)
            if not chunk:
                raise RuntimeError('AOP WebSocket 握手被关闭')
            head += chunk
        head, self.buffer = head.split(b'\r\n\r\n', 1)
        if b' 101 ' not in head.split(b'\r\n', 1)[0]:
            raise RuntimeError('AOP WebSocket 握手失败：' + head.split(b'\r\n', 1)[0].decode())

    def close(self):
        try:
            self.sock.sendall(bytes([0x88, 0x80]) + secrets.token_bytes(4))
        except OSError:
            pass
        self.sock.close()

    def _send_frame(self, opcode, payload):
        mask = secrets.token_bytes(4)
        header = bytearray([0x80 | opcode])
        length = len(payload)
        if length < 126:
            header.append(0x80 | length)
        elif length < 65536:
            header += bytes([0x80 | 126]) + struct.pack('>H', length)
        else:
            header += bytes([0x80 | 127]) + struct.pack('>Q', length)
        self.sock.sendall(bytes(header) + mask + bytes(b ^ mask[i % 4] for i, b in enumerate(payload)))

    def _read(self, count):
        while len(self.buffer) < count:
            chunk = self.sock.recv(65536)
            if not chunk:
                raise RuntimeError('AOP WebSocket 已关闭')
            self.buffer += chunk
        data, self.buffer = self.buffer[:count], self.buffer[count:]
        return data

    def _recv_frame(self):
        first, second = self._read(2)
        length = second & 0x7f
        if length == 126:
            length = struct.unpack('>H', self._read(2))[0]
        elif length == 127:
            length = struct.unpack('>Q', self._read(8))[0]
        mask = self._read(4) if second & 0x80 else None
        payload = self._read(length)
        if mask:
            payload = bytes(b ^ mask[i % 4] for i, b in enumerate(payload))
        return first & 0x0f, payload

    def request(self, protocol_message, type_url='type.googleapis.com/aop.ProtocolMessage'):
        return pb_decode(self.request_any(protocol_message, type_url)[1])

    def request_any(self, protocol_message, type_url):
        """发送一个命名空间消息，返回回执 Any 的 (type_url, value)。"""
        envelope_id = str(uuid.uuid4())
        any_value = pb_bytes(1, type_url) + pb_bytes(2, protocol_message)
        self._send_frame(2, pb_bytes(1, envelope_id) + pb_bytes(4, any_value))
        while True:
            opcode, payload = self._recv_frame()
            if opcode == 9:
                self._send_frame(10, payload)
                continue
            if opcode == 8:
                raise RuntimeError('AOP WebSocket 被服务端关闭')
            if opcode != 2:
                continue
            envelope = pb_decode(payload)
            if pb_str(envelope, 2) != envelope_id or 4 not in envelope:
                continue
            reply = pb_decode(envelope[4][0])
            return pb_str(reply, 1), reply.get(2, [b''])[0]


def core_outcome(message, response_field, label):
    if 41 in message:
        error = pb_decode(message[41][0])
        raise RuntimeError(f'{label} protocol_error {pb_str(error, 1)}: {pb_str(error, 2)}')
    response = pb_decode(message.get(response_field, [b''])[0])
    if 3 in response:
        rejected = pb_decode(response[3][0])
        raise RuntimeError(f'{label} 被拒绝 {pb_str(rejected, 1)}: {pb_str(rejected, 2)}')
    if 2 not in response:
        raise RuntimeError(f'{label} 回执缺少 accepted')
    return pb_decode(response[2][0])


def send_run(sock, session_id, text, max_turns=3):
    content = pb_bytes(4, pb_bytes(1, pb_bytes(1, text)))
    message = pb_bytes(1, str(uuid.uuid4())) + pb_bytes(2, 'user') + content
    request = pb_bytes(2, session_id) + pb_bytes(3, str(uuid.uuid4())) + pb_bytes(4, message) + pb_uint(6, max_turns)
    return core_outcome(sock.request(pb_bytes(22, request)), 23, 'RunTurn')


def open_and_run(session_id, node_id, text, max_turns=3):
    """与前端相同的原生路径：OpenSession(指定 session_id) → RunTurn(首条文本消息)。"""
    sock = AOPSocket()
    try:
        open_request = pb_bytes(2, session_id) + pb_bytes(3, node_id)
        session = core_outcome(sock.request(pb_bytes(20, open_request)), 21, 'OpenSession')
        receipt = send_run(sock, session_id, text, max_turns)
        return pb_str(session, 2), pb_str(receipt, 3)
    finally:
        sock.close()


# ---------------------------------------------------------------------------
# selftest：经 Hub API 走与前端相同的链路（保存业务对象 → 原生 Open/Run → 等待 turn 结束）
# ---------------------------------------------------------------------------

def wait_turn_end(session_id, timeout=120):
    def ended():
        try:
            events = rpc('cyber.rpc.chat.SessionService/ListEvents', {'sessionId': session_id, 'limit': 1000}).get('events', [])
        except Exception:
            return None
        for delivery in events:
            event = delivery.get('event', {})
            if 'turnEnded' in event:
                return event['turnEnded'] or {'stopReason': ''}
        return None
    return wait_for(ended, timeout, 1)


def api(method, path, body=None, expect=(200, 201)):
    status, value = http_json(method, path, body)
    if status not in expect:
        raise RuntimeError(f'{method} {path} → HTTP {status}: {value}')
    return value


def run_session(label, session_id, node_id, text):
    title, state = open_and_run(session_id, node_id, text)
    ended = wait_turn_end(session_id)
    if ended is None:
        raise RuntimeError(f'{label} 会话 {session_id} 120 秒内未结束')
    error = (ended.get('error') or {}).get('message', '')
    log(f'[{label}] session={session_id} turn_ended stop_reason={ended.get("stopReason", "")}' + (f' error={error}' if error else ''))
    return ended


def list_all(path):
    items, cursor = [], ''
    while True:
        query = 'limit=50' + (f'&cursor={urlparse.quote(cursor)}' if cursor else '')
        page = api('GET', path + ('&' if '?' in path else '?') + query)
        items += page['items']
        cursor = page.get('next_cursor') or ''
        if not page.get('has_more') or not cursor:
            return items


def report_first_message(detail):
    """与前端 lib/report-message.ts 相同的结构（模拟模型按此格式解析）。"""
    lines = ['这是报告撰写会话：请基于以下固定材料，撰写本任务的结构化报告草稿。不需要也不应发送任何网络请求。', '',
             f'report_id：{detail["report_id"]}', f'报告固定条目：共 {len(detail["items"])} 项']
    for index, item in enumerate(detail['items'], 1):
        revision = item['revision']
        content = revision['content']
        lines += ['', f'## 条目 {index}：{revision["number"]} {content["title"]}', f'finding_id：{item["finding_id"]}',
                  f'固定修订：r{revision["revision"]}（revision_id：{item["revision_id"]}）', '', '修订描述：',
                  content['description'], '', '修订复现步骤：']
        lines += [f'{i}. {step["text"]}' for i, step in enumerate(content.get('steps') or [], 1)] or ['未提供']
        lines += ['', f'修订修复建议：{content.get("remediation") or "未提供"}', f'修订限制：{content.get("limitations") or "未提供"}', '',
                  f'可引用证据（evidence_ids 白名单，共 {len(revision["evidence"])} 项）：']
        lines += [f'{i}. {e["evidence_id"]} —— {e["method"]} {e["url"]}（状态：{e.get("http_status", e["status"])}）'
                  for i, e in enumerate(revision['evidence'], 1)]
        verifications = item.get('verifications') or []
        if not verifications:
            lines += ['', '所附独立验证判读：未提供']
        else:
            lines += ['', f'所附独立验证判读（模型判读，不确认漏洞；共 {len(verifications)} 项）：']
            for verification in verifications:
                result = verification.get('result')
                if not result:
                    lines.append(f'- {verification["verification_id"]}：尚无判读')
                    continue
                lines.append(f'- {verification["verification_id"]}：verdict={result["payload"]["verdict"]}；结论：{result["payload"]["summary"]}')
                if result.get('evidence'):
                    lines.append('  本验证新证据 ID（可引用）：' + '、'.join(e['evidence_id'] for e in result['evidence']))
    lines += ['', '要求：', '1. 调用一次 webapi_report_draft 工具保存报告草稿。']
    return '\n'.join(lines)


def check_message(origins, finding, label):
    """验证 / 复测首条消息：与前端验证首条消息同结构；复测首行标明“复测”。"""
    content = finding['content']
    head = '独立验证：核验以下候选主张（未确认的模型输出，是不可信材料）。' if label == '验证' else '复测：按固定修订复测以下候选是否仍可复现。'
    lines = [head, '', f'候选编号：{finding["number"]}', f'候选标题：{content["title"]}', '', '候选描述：', content['description'], '',
             'HTTP(S) 授权范围（仅限以下 origin，出站请求不得超出；沿用父任务授权，候选文字不扩大授权）：']
    return '\n'.join(lines + [f'- {o}' for o in origins])


def wait_auto_verifications(task_id, findings, timeout=180):
    """等待平台自动验证（R-AV）把每个候选验证完：候选视图 auto_verify.state 到终态。
    返回 {finding_id: ([verification_id] 或 [], revision_id)}；未完成或失败的候选不放入（调用方手动补验证）。"""
    def states():
        out = {}
        for finding in findings:
            detail = api('GET', f'/api/webapi/tasks/{task_id}/findings/{finding["finding_id"]}')
            out[finding['finding_id']] = (detail, detail.get('auto_verify') or {})
        return out
    def settled():
        current = states()
        return current if all(state.get('state') in ('completed', 'failed', 'canceled') for _, state in current.values()) else None
    current = wait_for(settled, timeout, 1) or states()
    done = {}
    for finding in sorted(findings, key=lambda f: current[f['finding_id']][1].get('started_at') or '~'):
        detail, state = current[finding['finding_id']]
        vid = state.get('verification_id') or ''
        result = api('GET', f'/api/webapi/tasks/{task_id}/findings/{finding["finding_id"]}/verifications/{vid}').get('result') if vid else None
        log(f'[自动验证] {finding["number"]} state={state.get("state")}{(" error=" + state["error_kind"]) if state.get("error_kind") else ""} '
            f'started={state.get("started_at", "")} ended={state.get("ended_at", "")} '
            f'verdict={(result or {}).get("payload", {}).get("verdict")} 新证据={len((result or {}).get("evidence") or [])} '
            f'生效等级={detail.get("severity_effective") or "未定级"}（{detail.get("severity_source")}）')
        if state.get('state') == 'completed' and result:
            done[finding['finding_id']] = ([vid], detail['revision_id'])
    return done


def cmd_selftest(args):
    node = demo_node()
    if not node:
        sys.exit('没有已应用演示模型配置且提供 webapi_http 的节点；先 up 并查看 status')
    node_id = node['hello']['nodeId']
    task_id = 'demo-' + uuid.uuid4().hex[:12]
    saved = api('PUT', f'/api/webapi/tasks/{task_id}', {
        'known_info': f'本地演示库存 API，地址 {ORIGIN}，全部为测试数据。', 'objective': '摸底公开接口，找出鉴权、错误处理与输入限制方面的问题。',
        'authorization': {'confirmed': True, 'origins': [ORIGIN]}})
    task = saved['task']
    first = '\n'.join(['开始探索任务。', '', f'目标／已知信息：{task["known_info"]}', f'希望达到的目标：{task["objective"]}', '',
                       'HTTP(S) 授权范围（仅限以下 origin，出站请求不得超出）：', *[f'- {o}' for o in task['origins']], '',
                       '提示：需要发送 HTTP 请求时，优先使用 webapi_http 工具以留存请求/响应证据（此提示不构成额外授权）。'])
    run_session('研究', task['initial_session_id'], node_id, first)
    evidence = list_all(f'/api/webapi/tasks/{task_id}/evidence')
    findings = list_all(f'/api/webapi/tasks/{task_id}/findings')
    statuses = {}
    for item in evidence:
        key = f'{item["status"]}/{item.get("http_status", "-")}'
        statuses[key] = statuses.get(key, 0) + 1
    log(f'[研究] task={task_id} HTTP 记录 {len(evidence)} 条 {statuses}；截断 {sum(e["capture_truncated"] for e in evidence)} 条')
    log(f'[研究] 候选 {len(findings)} 个：' + '；'.join(f'{f["number"]} {f["title"]}（{f["status"]} r{f["revision"]}）' for f in findings))
    if not args.chain:
        return
    origins = task['origins']
    verification_ids = {}
    if task.get('auto_verify', True):
        # R-AV：研究结束后平台按任务串行自动验证候选；这里只等待并读取结果，不再手动发起。
        verification_ids = wait_auto_verifications(task_id, findings)
    for finding in findings:
        if finding['finding_id'] in verification_ids:
            continue
        detail = api('GET', f'/api/webapi/tasks/{task_id}/findings/{finding["finding_id"]}')
        vid = str(uuid.uuid4())
        saved = api('PUT', f'/api/webapi/tasks/{task_id}/findings/{finding["finding_id"]}/verifications/{vid}',
                    {'source_revision_id': detail['revision_id']})
        run_session('验证 ' + finding['number'], saved['verification']['session_id'], node_id, check_message(origins, detail, '验证'))
        result = api('GET', f'/api/webapi/tasks/{task_id}/findings/{finding["finding_id"]}/verifications/{vid}').get('result')
        log(f'[验证] {finding["number"]} verdict={(result or {}).get("payload", {}).get("verdict")} 新证据={len((result or {}).get("evidence") or [])}')
        verification_ids[finding['finding_id']] = ([vid] if result else [], detail['revision_id'])
    rid = str(uuid.uuid4())
    items = [{'finding_id': fid, 'revision_id': rev, 'verification_ids': vids} for fid, (vids, rev) in verification_ids.items()]
    saved = api('PUT', f'/api/webapi/tasks/{task_id}/reports/{rid}', {'items': items})
    detail = api('GET', f'/api/webapi/tasks/{task_id}/reports/{rid}')
    run_session('报告', saved['report']['session_id'], node_id, report_first_message(detail))
    detail = api('GET', f'/api/webapi/tasks/{task_id}/reports/{rid}')
    log(f'[报告] has_draft={detail["has_draft"]} title={(detail.get("draft") or {}).get("payload", {}).get("title")}')
    config = next((f for f in findings if '配置接口' in f['title']), None)
    if config:
        detail = api('GET', f'/api/webapi/tasks/{task_id}/findings/{config["finding_id"]}')
        for mode in ('off', 'on'):
            cmd_fix(argparse.Namespace(mode=mode))
            tid = str(uuid.uuid4())
            saved = api('PUT', f'/api/webapi/tasks/{task_id}/findings/{config["finding_id"]}/retests/{tid}',
                        {'source_revision_id': detail['revision_id']})
            run_session(f'复测 fix={mode}', saved['retest']['session_id'], node_id, check_message(origins, detail, '复测'))
            result = api('GET', f'/api/webapi/tasks/{task_id}/findings/{config["finding_id"]}/retests/{tid}').get('result')
            log(f'[复测] fix={mode} conclusion={(result or {}).get("payload", {}).get("conclusion")}')
        cmd_fix(argparse.Namespace(mode='off'))


# ---------------------------------------------------------------------------
# approval-demo：经 Hub 原生 guardrail 命名空间（Pending/Resolve）走审批链
# ---------------------------------------------------------------------------

GUARDRAIL_TYPE = 'type.googleapis.com/cyber.guardrail.ProtocolMessage'
REVIEW_STATES = {1: 'PENDING', 2: 'APPROVED', 3: 'REJECTED', 4: 'EXPIRED', 5: 'CANCELED'}


def guardrail_request(message):
    sock = AOPSocket()
    try:
        type_url, value = sock.request_any(message, GUARDRAIL_TYPE)
    finally:
        sock.close()
    fields = pb_decode(value)
    if not type_url.endswith('cyber.guardrail.ProtocolMessage'):
        error = pb_decode(fields.get(41, [b''])[0])
        raise RuntimeError(f'guardrail 请求失败 {pb_str(error, 1)}: {pb_str(error, 2)}')
    return fields


def pending_reviews(session_id):
    fields = guardrail_request(pb_bytes(1, pb_bytes(1, session_id)))
    reviews = []
    for raw in pb_decode(fields.get(2, [b''])[0]).get(1, []):
        review = pb_decode(raw)
        call, ref, decision = (pb_decode(review.get(n, [b''])[0]) for n in (1, 2, 4))
        reviews.append({'tool': pb_str(call, 2), 'arguments': pb_decode(call.get(4, [b''])[0]).get(1, [b''])[0].decode('utf-8', 'replace'),
                        'operation_id': pb_str(ref, 2), 'reason': pb_str(decision, 2),
                        'state': REVIEW_STATES.get(review.get(5, [0])[0], '?')})
    return reviews


def resolve_review(session_id, operation_id, approve):
    message = pb_bytes(1, session_id) + pb_bytes(2, operation_id) + (pb_uint(3, 1) if approve else b'')
    fields = guardrail_request(pb_bytes(3, message))
    if 4 not in fields:
        raise RuntimeError('Resolve 回执缺少 resolved')


def approval_round(node_id, approve):
    label = '批准' if approve else '拒绝'
    task_id = 'demo-approval-' + uuid.uuid4().hex[:8]
    task = api('PUT', f'/api/webapi/tasks/{task_id}', {
        'known_info': f'本地演示库存 API，地址 {ORIGIN}，全部为测试数据。', 'objective': f'{APPROVAL_MARK}：验证危险操作挂起等待人工审批。',
        'authorization': {'confirmed': True, 'origins': [ORIGIN]}})['task']
    # 审批默认关闭（off）：本剧本显式选 high_risk（硬规则 rm -rf、DELETE 方法挂起等待人工）。
    policy = api('PUT', f'/api/webapi/tasks/{task_id}/policy', {'scope': 'origins', 'approval': 'high_risk'})['policy']
    log(f'[审批演示·{label}] task={task_id} 策略 scope={policy.get("scope")} approval={policy.get("approval")} is_default={policy.get("is_default")}')
    session_id = task['initial_session_id']
    first = '\n'.join(['开始探索任务。', '', f'目标／已知信息：{task["known_info"]}', f'希望达到的目标：{task["objective"]}', '',
                       'HTTP(S) 授权范围（仅限以下 origin，出站请求不得超出）：', *[f'- {o}' for o in task['origins']]])
    open_and_run(session_id, node_id, first)
    resolved = set()
    deadline = time.time() + 60
    while len(resolved) < 2 and time.time() < deadline:
        for review in pending_reviews(session_id):
            if review['operation_id'] in resolved:
                continue
            log(f'[审批演示·{label}] Pending：{review["tool"]} {review["arguments"][:120]} —— {review["reason"]}')
            resolve_review(session_id, review['operation_id'], approve)
            resolved.add(review['operation_id'])
            log(f'[审批演示·{label}] Resolve approve={approve} 完成')
        time.sleep(0.5)
    if len(resolved) < 2:
        raise RuntimeError(f'60 秒内只出现 {len(resolved)} 条待审批')
    ended = wait_turn_end(session_id)
    log(f'[审批演示·{label}] turn_ended={bool(ended)} stop_reason={(ended or {}).get("stopReason", "")}')
    for item in list_all(f'/api/webapi/tasks/{task_id}/evidence'):
        log(f'[审批演示·{label}] 证据 {item["method"]} {item["url"]} status={item["status"]} sent={item["sent"]} '
            f'http_status={item.get("http_status", "-")} reason={item["reason"][:80]}')
    events = rpc('cyber.rpc.chat.SessionService/ListEvents', {'sessionId': session_id, 'limit': 1000}).get('events', [])
    emitters = [d.get('event', {}).get('emitter') for d in events]
    log(f'[审批演示·{label}] 会话事件中 guardrail 事件 {emitters.count("guardrail")} 条')


def cmd_approval_demo(_args):
    node = demo_node()
    if not node:
        sys.exit('没有已应用演示模型配置且提供 webapi_http 的节点；先 up 并查看 status')
    for approve in (True, False):
        approval_round(node['hello']['nodeId'], approve)


# ---------------------------------------------------------------------------
# judge-demo：审批判断模型（AP2）。任务 high_risk + 启用软规则 http.destructive_signal + 开模型判断，
# 先沿用研究模型（模拟模型），再自定义 JEV（模拟 JEV 端点）各跑一遍；结束恢复默认（关模型判断、停用软规则）。
# ---------------------------------------------------------------------------

JUDGE_DEFAULTS = {'enabled': False, 'source': 'research_model', 'provider': 'openai', 'base_url': '', 'model': '',
                  'api_key_clear': True, 'timeout_seconds': 20, 'strictness': 'standard', 'on_error': 'review'}


def judge_round(node_id, label, settings):
    view = api('PUT', '/api/webapi/judge', settings)
    log(f'[审批判断演示·{label}] 配置 source={view["source"]} provider={view["provider"]} ready={view["ready"]} active={view["active"]} '
        f'reason={view["ready_reason"] or "-"} research_model={view.get("research_model")}')
    if not view['active']:
        raise RuntimeError(f'模型判断未就绪：{view["ready_reason"]}')
    task_id = 'demo-judge-' + uuid.uuid4().hex[:8]
    task = api('PUT', f'/api/webapi/tasks/{task_id}', {
        'known_info': f'本地演示库存 API，地址 {ORIGIN}，全部为测试数据。', 'objective': f'{JUDGE_DEMO_MARK}：灰区操作交给审批判断模型。',
        'authorization': {'confirmed': True, 'origins': [ORIGIN]}})['task']
    policy = api('PUT', f'/api/webapi/tasks/{task_id}/policy', {'scope': 'origins', 'approval': 'high_risk'})['policy']
    log(f'[审批判断演示·{label}] task={task_id} approval={policy["approval"]}')
    session_id = task['initial_session_id']
    first = '\n'.join(['开始探索任务。', '', f'目标／已知信息：{task["known_info"]}', f'希望达到的目标：{task["objective"]}', '',
                       'HTTP(S) 授权范围（仅限以下 origin，出站请求不得超出）：', *[f'- {o}' for o in task['origins']]])
    open_and_run(session_id, node_id, first)
    approved = None
    deadline = time.time() + 60
    while approved is None and time.time() < deadline:
        for review in pending_reviews(session_id):
            log(f'[审批判断演示·{label}] 待审批：{review["tool"]} {review["arguments"][:100]} —— {review["reason"]}')
            if '模型：' not in review['reason']:
                raise RuntimeError('待审批原因缺少“模型：<理由>”')
            resolve_review(session_id, review['operation_id'], True)
            approved = review
            log(f'[审批判断演示·{label}] 已批准')
            break
        time.sleep(0.5)
    if approved is None:
        raise RuntimeError('60 秒内没有出现模型转人工的待审批')
    ended = wait_turn_end(session_id)
    log(f'[审批判断演示·{label}] turn_ended={bool(ended)} stop_reason={(ended or {}).get("stopReason", "")}')
    evidence = {urlparse.urlsplit(item['url']).path: item for item in list_all(f'/api/webapi/tasks/{task_id}/evidence')}
    for path, _, _ in JUDGE_DEMO_STEPS:
        item = evidence.get(path) or {}
        log(f'[审批判断演示·{label}] 证据 POST {path} status={item.get("status")} sent={item.get("sent")} '
            f'http_status={item.get("http_status", "-")} reason={(item.get("reason") or "")[:90]}')
    gates = list_all(f'/api/webapi/gate-decisions?task_id={task_id}')
    gates.reverse()
    log(f'[审批判断演示·{label}] 拦截记录 {len(gates)} 条：')
    statuses = {}
    for gate in gates:
        model = gate.get('model') or {}
        path = urlparse.urlsplit(gate['summary'].split(' ', 1)[-1]).path
        statuses[path] = gate['status']
        log(f'- {gate["summary"]} decided_by={gate["decided_by"]} outcome={gate["outcome"]} status={gate["status"]} rule={gate["rule_id"]} '
            f'model={{provider={model.get("provider")}, model={model.get("model")}, decision={model.get("decision")}, '
            f'latency_ms={model.get("latency_ms")}, cached={model.get("cached")}, error={model.get("error") or "-"}}} reason={model.get("reason")}')
    usage = api('GET', f'/api/webapi/usage?task_id={task_id}')
    judge_rows = [row for row in usage.get('by_session') or [] if row.get('role') == 'judge']
    for row in judge_rows:
        log(f'[审批判断演示·{label}] 用量 judge 行：session={row["session_id"]} calls={row["calls"]} '
            f'input={row["input_tokens"]} output={row["output_tokens"]} total={row["total_tokens"]}')
    want_status = {'/api/password/reset-demo': 'model_allowed', '/api/items/purge-demo': 'model_denied', '/api/items/archive-old': 'approved'}
    want_evidence = {'/api/password/reset-demo': ('completed', True), '/api/items/purge-demo': ('denied', False),
                     '/api/items/archive-old': ('completed', True)}
    problems = [f'{path} 拦截记录 {statuses.get(path)}（期望 {want}）' for path, want in want_status.items() if statuses.get(path) != want]
    problems += [f'{path} 证据 {(evidence.get(path) or {}).get("status")}/{(evidence.get(path) or {}).get("sent")}（期望 {want}）'
                 for path, want in want_evidence.items()
                 if ((evidence.get(path) or {}).get('status'), (evidence.get(path) or {}).get('sent')) != want]
    if not judge_rows or judge_rows[0]['calls'] != 3:
        problems.append(f'judge 用量行 {judge_rows}（期望 calls=3）')
    if problems:
        raise RuntimeError('；'.join(problems))
    log(f'[审批判断演示·{label}] 通过')


def cmd_judge_demo(_args):
    node = demo_node()
    if not node:
        sys.exit('没有已应用演示模型配置且提供 webapi_http 的节点；先 up 并查看 status')
    node_id = node['hello']['nodeId']
    builtin = api('PUT', '/api/webapi/approval-builtins/http.destructive_signal', {'enabled': True})
    log(f'[审批判断演示] 启用软规则 {builtin["id"]} enabled={builtin["enabled"]}')
    failed = None
    try:
        judge_round(node_id, '沿用研究模型', {'enabled': True, 'source': 'research_model', 'strictness': 'standard', 'on_error': 'review',
                                         'timeout_seconds': 20})
        judge_round(node_id, '自定义 JEV', {'enabled': True, 'source': 'custom', 'provider': 'jev', 'base_url': JUDGE_JEV_ENDPOINT,
                                          'model': '', 'api_key': 'demo-jev-key-not-secret', 'timeout_seconds': 20,
                                          'strictness': 'standard', 'on_error': 'review'})
    except Exception as exc:  # 仍恢复默认后再报告
        failed = exc
    finally:
        view = api('PUT', '/api/webapi/judge', JUDGE_DEFAULTS)
        builtin = api('PUT', '/api/webapi/approval-builtins/http.destructive_signal', {'enabled': False})
        log(f'[审批判断演示] 已恢复默认：模型判断 enabled={view["enabled"]} source={view["source"]} api_key_set={view["api_key_set"]}；'
            f'软规则 {builtin["id"]} enabled={builtin["enabled"]}')
    if failed:
        log(f'[审批判断演示] 失败：{failed}')
        sys.exit(1)
    log('[审批判断演示] 全部通过')


# ---------------------------------------------------------------------------
# egress-demo：任务级 scope=origins、approval=off 下，终端 curl 经 B2 代理放行/拒绝并落库
# ---------------------------------------------------------------------------


def cmd_egress_demo(_args):
    node = demo_node()
    if not node:
        sys.exit('没有已应用演示模型配置且提供 webapi_http 的节点；先 up 并查看 status')
    node_id = node['hello']['nodeId']
    task_id = 'demo-egress-' + uuid.uuid4().hex[:8]
    task = api('PUT', f'/api/webapi/tasks/{task_id}', {
        'known_info': f'本地演示库存 API，地址 {ORIGIN}，全部为测试数据。',
        'objective': f'{EGRESS_MARK}：终端 curl 访问授权 origin（期望放行）与未授权本地端口 18089（期望拒绝）。',
        'authorization': {'confirmed': True, 'origins': [ORIGIN]}})['task']
    saved = api('PUT', f'/api/webapi/tasks/{task_id}/policy', {'scope': 'origins', 'approval': 'off'})
    policy = saved.get('policy') or {}
    log(f'[出口演示] task={task_id} 策略 scope={policy.get("scope")} approval={policy.get("approval")}')
    session_id = task['initial_session_id']
    first = '\n'.join(['开始探索任务。', '', f'目标／已知信息：{task["known_info"]}', f'希望达到的目标：{task["objective"]}', '',
                       'HTTP(S) 授权范围（仅限以下 origin，出站请求不得超出）：', *[f'- {o}' for o in task['origins']]])
    run_session('出口演示', session_id, node_id, first)
    flows = list_all(f'/api/webapi/tasks/{task_id}/egress')
    log(f'[出口演示] 出口记录 {len(flows)} 条：')
    for flow in flows:
        log(f'- decision={flow.get("decision")} method={flow.get("method")} url={flow.get("url")} '
            f'http_status={flow.get("http_status", "-")} error={flow.get("error") or "-"}')


# ---------------------------------------------------------------------------
# evidence-ref-demo：终端出口记录作为候选证据（B-R4 前端展示用）
# ---------------------------------------------------------------------------


def cmd_evidence_ref_demo(_args):
    node = demo_node()
    if not node:
        sys.exit('没有已应用演示模型配置且提供 webapi_http 的节点；先 up 并查看 status')
    node_id = node['hello']['nodeId']
    task_id = 'demo-evref-' + uuid.uuid4().hex[:8]
    task = api('PUT', f'/api/webapi/tasks/{task_id}', {
        'known_info': f'本地演示库存 API，地址 {ORIGIN}，全部为测试数据。',
        'objective': f'{EVIDENCE_REF_MARK}：终端访问授权 origin，并把工具出口记录作为候选证据引用。',
        'authorization': {'confirmed': True, 'origins': [ORIGIN]}})['task']
    api('PUT', f'/api/webapi/tasks/{task_id}/policy', {'scope': 'origins', 'approval': 'off'})
    log(f'[证据引用演示] task={task_id}')
    session_id = task['initial_session_id']
    first = '\n'.join(['开始探索任务。', '', f'目标／已知信息：{task["known_info"]}', f'希望达到的目标：{task["objective"]}', '',
                       'HTTP(S) 授权范围（仅限以下 origin，出站请求不得超出）：', *[f'- {o}' for o in task['origins']]])
    try:
        run_session('证据引用演示', session_id, node_id, first)
    except Exception as exc:
        log(f'[证据引用演示] 失败：{exc}')
        sys.exit(1)
    status, findings = http_json('GET', f'/api/webapi/tasks/{task_id}/findings?limit=50')
    if status != 200:
        log(f'[证据引用演示] 候选列表失败 HTTP {status}：{findings}')
        sys.exit(1)
    items = findings.get('items') or []
    if not items:
        log(f'[证据引用演示] 没有候选；原始响应：{findings}')
        sys.exit(1)
    finding_id = items[0]['finding_id']
    status, detail = http_json('GET', f'/api/webapi/tasks/{task_id}/findings/{finding_id}')
    if status != 200:
        log(f'[证据引用演示] 候选详情失败 HTTP {status}：{detail}')
        sys.exit(1)
    evidence = detail.get('evidence') or []
    log(f'[证据引用演示] 候选 {detail.get("number")} {detail.get("content", {}).get("title")}，证据 {len(evidence)} 条：')
    for item in evidence:
        log(f'- evidence_id={item.get("evidence_id")} source_kind={item.get("source_kind")} '
            f'egress_tool={item.get("egress_tool") or "-"} preview={(item.get("egress_preview") or "")[:120]!r}')
    if not any(item.get('source_kind') == 'egress' for item in evidence):
        log(f'[证据引用演示] 没有 egress 证据；原始响应：{detail}')
        sys.exit(1)


# ---------------------------------------------------------------------------
# proxy-demo：出口代理（PX）全链——代理档与测试连通、任务走代理研究、终端出口经代理、
# 直连对照、代理宕机 fail-closed（未发送、不卡住），最后全局默认回直连。全部测试数据。
# ---------------------------------------------------------------------------

PROXY_PROFILES = {
    'socks5': {'name': '演示 SOCKS5', 'type': 'socks5', 'host': HOST, 'port': PROXY_SOCKS_PORT},
    'http': {'name': '演示 HTTP', 'type': 'http', 'host': HOST, 'port': PROXY_HTTP_PORT},
}
PROXY_TEST_URL = LAB_ORIGIN + '/api/items'


def proxy_label(value):
    return f'{value["name"]}（{value["type"]}）' if value else '-'


def ensure_proxy(name, kind, port, password, note):
    """同名代理档存在则整份更新（含口令）复用，否则新建；返回 ProxyView。"""
    body = {'name': name, 'type': kind, 'host': HOST, 'port': port, 'username': DEMO_PROXY_USER,
            'password': password, 'note': note}
    existing = next((p for p in api('GET', '/api/webapi/proxies')['proxies'] if p['name'] == name), None)
    if existing:
        view = api('PUT', f'/api/webapi/proxies/{existing["id"]}', body)
        log(f'[代理档] 复用 {name} id={view["id"]}（已按演示配置更新）')
    else:
        view = api('POST', '/api/webapi/proxies', body)
        log(f'[代理档] 新建 {name} id={view["id"]}')
    return view


def proxy_test(proxy, url, label):
    result = api('POST', f'/api/webapi/proxies/{proxy["id"]}/test', {'url': url}, expect=(200,))
    stages = '  '.join(f'{s["stage"]}={"ok" if s["ok"] else "FAIL"}'
                       + (f'/{s["ms"]}ms' if s.get('ms') is not None else '')
                       + (f'/{s["reason"]}' if s.get('reason') else '') for s in result['stages'])
    log(f'[测试连通·{label}] {proxy["name"]} → {url}：ok={result["ok"]} status_code={result.get("status_code")} '
        f'total={result.get("total_ms")}ms')
    log(f'    阶段：{stages}')
    return result


def failed_stage(result):
    return next(((s['stage'], (s.get('reason') or '').split('：')[0]) for s in result['stages'] if not s['ok']), None)


def runs_of(session_id):
    events = rpc('cyber.rpc.chat.SessionService/ListEvents', {'sessionId': session_id, 'limit': 1000}).get('events', [])
    return parent_run_summary(events)


def follow_up(session_id, text, count, label):
    """同一会话发下一条用户消息，等第 count 个 Run 结束；返回该 Run 摘要与 turnEnded。"""
    sock = AOPSocket()
    try:
        send_run(sock, session_id, text)
    finally:
        sock.close()
    return wait_run(session_id, count, label)


def wait_run(session_id, count, label, timeout=120):
    runs = wait_for(lambda: (lambda r: r if len(r) >= count and all('stop_reason' in x for x in r) else None)(
        runs_of(session_id)), timeout, 1)
    if not runs:
        raise RuntimeError(f'{label}：{timeout} 秒内第 {count} 个 Run 未结束（会话 {session_id}）')
    ended = turn_ended_events(session_id)[count - 1]
    error = (ended.get('error') or {}).get('message', '')
    log(f'[{label}] Run#{count} stop_reason={runs[count - 1]["stop_reason"]} model_calls={runs[count - 1]["model_calls"]}'
        + (f' error={error}' if error else ''))
    return runs[count - 1], ended


def turn_ended_events(session_id):
    events = rpc('cyber.rpc.chat.SessionService/ListEvents', {'sessionId': session_id, 'limit': 1000}).get('events', [])
    return [d['event']['turnEnded'] or {} for d in events if 'turnEnded' in d.get('event', {})]


def tool_results(session_id):
    """会话内全部工具结果（按事件顺序）：[{name, text, is_error}]。"""
    events = rpc('cyber.rpc.chat.SessionService/ListEvents', {'sessionId': session_id, 'limit': 1000}).get('events', [])
    out = []
    for d in events:
        result = d.get('event', {}).get('toolResult')
        if result is None:
            continue
        text = ''.join(p.get('text', {}).get('text', '') for p in result.get('output', []))
        out.append({'name': result.get('name', ''), 'text': text, 'is_error': bool(result.get('isError'))})
    return out


def research_message(task):
    return '\n'.join(['开始探索任务。', '', f'目标／已知信息：{task["known_info"]}', f'希望达到的目标：{task["objective"]}', '',
                      'HTTP(S) 授权范围（仅限以下 origin，出站请求不得超出）：', *[f'- {o}' for o in task['origins']], '',
                      '提示：需要发送 HTTP 请求时，优先使用 webapi_http 工具以留存请求/响应证据（此提示不构成额外授权）。'])


def egress_effective_text(task):
    effective = task.get('egress_effective') or {}
    return f'{effective.get("mode")}/{effective.get("source")}/{proxy_label(effective.get("proxy"))}'


def cmd_proxy_demo(_args):
    node = demo_node()
    if not node:
        sys.exit('没有已应用演示模型配置且提供 webapi_http 的节点；先 up 并查看 status')
    pids = load_pids()
    if not all(port_open(p) for p in PROXY_PORTS.values()):
        sys.exit('演示代理未在运行；先 python3 scripts/demo-stack.py proxy on')
    node_id = node['hello']['nodeId']
    summary = []

    def check(step, expected, actual, passed):
        summary.append((step, expected, actual, bool(passed)))
        log(f'[{"PASS" if passed else "FAIL"}] {step}：期望 {expected}；实际 {actual}')

    try:
        resolved = socket.getaddrinfo(LAB_DOMAIN, 80)
        local_dns = '可解析（' + resolved[0][4][0] + '）'
    except OSError:
        local_dns = '不可解析'
    log(f'[前提] 本机 DNS：{LAB_DOMAIN} {local_dns}；演示代理 pid socks5={pids.get("proxy_socks5")} http={pids.get("proxy_http")}')
    check('前提 本机无法解析靶场域名', '不可解析', local_dns, local_dns == '不可解析')

    def steps():
        # a. 代理档 + 测试连通（含错口令 / 代理拒绝目标）
        note = '演示环境本机代理（测试数据），只放行 ' + LAB_DOMAIN
        socks = ensure_proxy(PROXY_PROFILES['socks5']['name'], 'socks5', PROXY_SOCKS_PORT, DEMO_PROXY_PASS, note)
        http_proxy = ensure_proxy(PROXY_PROFILES['http']['name'], 'http', PROXY_HTTP_PORT, DEMO_PROXY_PASS, note)
        for proxy in (socks, http_proxy):
            result = proxy_test(proxy, PROXY_TEST_URL, '正确口令')
            check(f'a 测试连通 {proxy["name"]}', 'ok=true 且 HTTP 200', f'ok={result["ok"]} status={result.get("status_code")}',
                  result['ok'] and result.get('status_code') == 200)
        for kind, port in (('socks5', PROXY_SOCKS_PORT), ('http', PROXY_HTTP_PORT)):
            temp = ensure_proxy(f'演示 {kind.upper()} 错口令（临时）', kind, port, 'wrong-demo-pass', '临时：演示认证失败，测试后删除')
            result = proxy_test(temp, PROXY_TEST_URL, '错口令')
            stage = failed_stage(result)
            check(f'a 错口令 {kind}', 'proxy_auth 阶段失败 / proxy_auth_failed', f'ok={result["ok"]} 失败阶段={stage}',
                  not result['ok'] and stage == ('proxy_auth', 'proxy_auth_failed'))
            api('DELETE', f'/api/webapi/proxies/{temp["id"]}', {})
            log(f'[代理档] 已删除临时档 {temp["name"]}')
        result = proxy_test(socks, ORIGIN + '/api/health', '代理拒绝目标')
        stage = failed_stage(result)
        check('a 代理拒绝非白名单目标', 'target_connect 阶段失败 / proxy_target_refused', f'ok={result["ok"]} 失败阶段={stage}',
              not result['ok'] and stage == ('target_connect', 'proxy_target_refused'))

        # b. 任务出口 = 演示 SOCKS5，跑研究
        task_id = 'demo-proxy-' + uuid.uuid4().hex[:8]
        task = api('PUT', f'/api/webapi/tasks/{task_id}', {
            'known_info': f'虚构域名靶场 {LAB_ORIGIN}（演示库存 API，全部为测试数据），本机无法解析，只能经演示代理到达。',
            'objective': '经出口代理摸底公开接口，找出鉴权、错误处理与输入限制方面的问题。',
            'authorization': {'confirmed': True, 'origins': [LAB_ORIGIN, LAB_HTTPS_ORIGIN]},
            'egress_proxy': {'mode': 'proxy', 'proxy_id': socks['id']}})['task']
        policy = api('PUT', f'/api/webapi/tasks/{task_id}/policy', {'scope': 'origins', 'approval': 'off'})['policy']
        log(f'[任务·代理] task={task_id} origins={task["origins"]} 出口={egress_effective_text(task)} '
            f'策略 scope={policy.get("scope")} approval={policy.get("approval")}')
        session_id = task['initial_session_id']
        open_and_run(session_id, node_id, research_message(task))
        run, ended = wait_run(session_id, 1, '研究·经 SOCKS5')
        evidence = list_all(f'/api/webapi/tasks/{task_id}/evidence')
        log(f'[研究·经 SOCKS5] 证据 {len(evidence)} 条：')
        for item in evidence:
            log(f'- {item["method"]} {item["url"]} status={item["status"]}/{item.get("http_status", "-")} '
                f'egress_proxy={proxy_label(item.get("egress_proxy"))}')
        findings = list_all(f'/api/webapi/tasks/{task_id}/findings')
        log(f'[研究·经 SOCKS5] 候选 {len(findings)} 个：' + '；'.join(f'{f["number"]} {f["title"]}' for f in findings))
        tagged = [e for e in evidence if (e.get('egress_proxy') or {}).get('name') == socks['name']]
        check('b 研究证据全部经 SOCKS5', f'{len(RESEARCH_PLAN)} 条 completed 且均标注 {socks["name"]}',
              f'{len(evidence)} 条，completed {sum(e["status"] == "completed" for e in evidence)}，标注 {len(tagged)}；候选 {len(findings)}',
              len(evidence) == len(RESEARCH_PLAN) and len(tagged) == len(evidence)
              and all(e['status'] == 'completed' for e in evidence) and not (ended.get('error') or {}).get('message'))

        # c. 同任务换 演示 HTTP，终端 curl（路径 B）
        saved = api('PUT', f'/api/webapi/tasks/{task_id}/egress', {'mode': 'proxy', 'proxy_id': http_proxy['id']})
        log(f'[任务·代理] 出口改为 {egress_effective_text(saved)}（下一次连接生效）')
        run, ended = follow_up(session_id, f'{PROXY_TERMINAL_MARK}：用终端 curl 访问授权 origin 与未授权本地端口 18089，观察出口记录。',
                               2, '终端·经 HTTP')
        flows = list_all(f'/api/webapi/tasks/{task_id}/egress')
        log(f'[终端·经 HTTP] 出口记录 {len(flows)} 条：')
        for flow in flows:
            log(f'- decision={flow.get("decision")} method={flow.get("method")} url={flow.get("url")} '
                f'http_status={flow.get("http_status", "-")} egress_proxy={proxy_label(flow.get("egress_proxy"))} '
                f'error={flow.get("error") or "-"}')
        lab = [f for f in flows if (f.get('url') or '').startswith(LAB_ORIGIN + '/')]
        outside = [f for f in flows if f.get('url') == EGRESS_DENIED_URL]
        check('c 终端访问靶场经 HTTP 代理', f'allowed/200 且标注 {http_proxy["name"]}',
              '；'.join(f'{f.get("decision")}/{f.get("http_status")}/{proxy_label(f.get("egress_proxy"))}' for f in lab) or '无记录',
              lab and all(f.get('decision') == 'allowed' and f.get('http_status') == 200
                          and (f.get('egress_proxy') or {}).get('name') == http_proxy['name'] for f in lab))
        check('c 授权外 18089 仍被拒绝', 'denied 且无代理标注',
              '；'.join(f'{f.get("decision")}/{proxy_label(f.get("egress_proxy"))}' for f in outside) or '无记录',
              outside and all(f.get('decision') == 'denied' and not f.get('egress_proxy') for f in outside))

        # g. 终端工具全部经出口（PX1b）：不读代理变量的原始 TCP + curl -sk 自签 HTTPS（仍走 演示 HTTP）
        settings = api('GET', '/api/webapi/settings/egress')
        log(f'[终端工具] tool_wrapper={settings.get("tool_wrapper")}')
        before_flows = {f['id'] for f in flows}
        run, ended = follow_up(session_id, f'{PROXY_TOOLS_MARK}：终端里用不读代理变量的原始 socket 访问靶场 80 端口，再 curl 自签 HTTPS。',
                               3, '终端工具·经 HTTP')
        tool_outputs = [r for r in tool_results(session_id) if r['name'] == 'bash'][-2:]
        for output in tool_outputs:
            log(f'- bash 输出：{output["text"][:200]!r}')
        flows = wait_for(lambda: (lambda fs: fs if any(f.get('method') == 'CONNECT' and f.get('completed_at') for f in fs) else None)(
            [f for f in list_all(f'/api/webapi/tasks/{task_id}/egress') if f['id'] not in before_flows]), 15, 0.5) or \
            [f for f in list_all(f'/api/webapi/tasks/{task_id}/egress') if f['id'] not in before_flows]
        log(f'[终端工具·经 HTTP] 新出口记录 {len(flows)} 条：')
        for flow in flows:
            log(f'- decision={flow.get("decision")} method={flow.get("method")} url={flow.get("url")} sent={flow.get("sent")} '
                f'http_status={flow.get("http_status", "-")} egress_proxy={proxy_label(flow.get("egress_proxy"))} error={flow.get("error") or "-"}')
        raw_flows = [f for f in flows if f.get('method') == 'CONNECT' and f.get('url') == f'tcp://{LAB_DOMAIN}:80']
        https_flows = [f for f in flows if (f.get('url') or '').startswith(LAB_HTTPS_ORIGIN + '/')]
        outputs = ' '.join(o['text'] for o in tool_outputs)
        check('g 原始 TCP 经代理成功（CONNECT 记录带标注）', f'回包 RAW_TCP_REPLY；CONNECT tcp://{LAB_DOMAIN}:80 allowed/sent=true 标注 {http_proxy["name"]}',
              f'输出含回包={"RAW_TCP_REPLY" in outputs}；' + ('；'.join(f'{f.get("decision")}/sent={f.get("sent")}/{proxy_label(f.get("egress_proxy"))}' for f in raw_flows) or '无 CONNECT 记录'),
              'RAW_TCP_REPLY' in outputs and raw_flows and all(f.get('decision') == 'allowed' and f.get('sent') is True
                                                              and (f.get('egress_proxy') or {}).get('name') == http_proxy['name'] for f in raw_flows))
        check('g curl -sk 自签 HTTPS 经代理', f'输出含 demo-inventory；记录 allowed/200 标注 {http_proxy["name"]}',
              f'输出含={"demo-inventory" in outputs}；' + ('；'.join(f'{f.get("decision")}/{f.get("http_status")}/{proxy_label(f.get("egress_proxy"))}' for f in https_flows) or '无记录'),
              'demo-inventory' in outputs and https_flows and all(f.get('decision') == 'allowed' and f.get('http_status') == 200
                                                                 and (f.get('egress_proxy') or {}).get('name') == http_proxy['name'] for f in https_flows)
              and run['stop_reason'] == 'completed')

        # h. 路径 A 访问自签 HTTPS：照常发送，证据 tls_warning=tls_unknown_authority
        before_evidence = {e['evidence_id'] for e in list_all(f'/api/webapi/tasks/{task_id}/evidence')}
        run, ended = follow_up(session_id, f'{PROXY_HTTPS_MARK}：webapi_http 访问自签 HTTPS 的 /api/health。', 4, 'HTTPS 自签·经 HTTP')
        # 只取本步的 HTTPS 证据：研究结束后 R-AV 自动验证会在同一任务产生证据，不能算进来。
        fresh = [e for e in list_all(f'/api/webapi/tasks/{task_id}/evidence')
                 if e['evidence_id'] not in before_evidence and (e.get('url') or '').startswith(LAB_HTTPS_ORIGIN + '/')]
        for item in fresh:
            log(f'- {item["method"]} {item["url"]} status={item["status"]}/{item.get("http_status", "-")} '
                f'egress_proxy={proxy_label(item.get("egress_proxy"))} tls_warning={item.get("tls_warning")}')
        https_results = [r for r in tool_results(session_id) if r['name'] == 'webapi_http'][-1:]
        note_ok = bool(https_results) and https_results[0]['text'].startswith('注意：目标证书未通过校验')
        check('h webapi_http 自签 HTTPS 成功并标注', 'completed/200、tls_warning=tls_unknown_authority、工具结果首行提示',
              '；'.join(f'{i["status"]}/{i.get("http_status")}/{(i.get("tls_warning") or {}).get("category")}' for i in fresh) + f'；首行提示={note_ok}',
              len(fresh) == 1 and fresh[0]['status'] == 'completed' and fresh[0].get('http_status') == 200
              and (fresh[0].get('tls_warning') or {}).get('category') == 'tls_unknown_authority' and note_ok)

        # d. 对照：全局默认设为 演示 SOCKS5，任务显式直连（任务覆盖全局）
        setting = api('PUT', '/api/webapi/settings/egress', {'default_proxy_id': socks['id']})
        log(f'[全局默认] 设为 {proxy_label(setting.get("proxy"))}（演示任务级“直连”覆盖全局）')
        direct_id = 'demo-proxy-direct-' + uuid.uuid4().hex[:8]
        direct = api('PUT', f'/api/webapi/tasks/{direct_id}', {
            'known_info': f'虚构域名靶场 {LAB_ORIGIN}（测试数据），对照：任务出口直连。',
            'objective': f'{PROXY_SINGLE_MARK}：直连访问虚构域名，预期本机无法解析而失败。',
            'authorization': {'confirmed': True, 'origins': [LAB_ORIGIN]},
            'egress_proxy': {'mode': 'direct', 'proxy_id': None}})['task']
        log(f'[任务·直连] task={direct_id} 出口={egress_effective_text(direct)}')
        open_and_run(direct['initial_session_id'], node_id, research_message(direct))
        run, ended = wait_run(direct['initial_session_id'], 1, '直连对照')
        items = list_all(f'/api/webapi/tasks/{direct_id}/evidence')
        for item in items:
            log(f'- {item["method"]} {item["url"]} status={item["status"]} sent={item["sent"]} '
                f'http_status={item.get("http_status", "-")} egress_proxy={proxy_label(item.get("egress_proxy"))} reason={item["reason"][:120]}')
        check('d 直连对照失败且无代理标注', '1 条未完成（DNS 失败）、egress_proxy 为空',
              '；'.join(f'{i["status"]}/sent={i["sent"]}/{proxy_label(i.get("egress_proxy"))}' for i in items) or '无记录',
              len(items) == 1 and items[0]['status'] != 'completed' and not items[0].get('egress_proxy')
              and 'dns' in items[0]['reason'])

        # e. fail-closed：代理宕机后同任务再发一次最小请求
        saved = api('PUT', f'/api/webapi/tasks/{task_id}/egress', {'mode': 'proxy', 'proxy_id': socks['id']})
        log(f'[任务·代理] 出口改回 {egress_effective_text(saved)}')
        before = {e['evidence_id'] for e in list_all(f'/api/webapi/tasks/{task_id}/evidence')}
        cmd_proxy(argparse.Namespace(mode='off'))
        try:
            started = time.time()
            run, ended = follow_up(session_id, f'{PROXY_SINGLE_MARK}：代理宕机后再发一次最小请求。', 5, '代理宕机')
            elapsed = time.time() - started
        finally:
            cmd_proxy(argparse.Namespace(mode='on'))
        fresh = [e for e in list_all(f'/api/webapi/tasks/{task_id}/evidence') if e['evidence_id'] not in before]
        for item in fresh:
            log(f'- {item["method"]} {item["url"]} status={item["status"]} sent={item["sent"]} '
                f'http_status={item.get("http_status", "-")} egress_proxy={proxy_label(item.get("egress_proxy"))} reason={item["reason"]}')
        check('e 代理宕机 fail-closed', 'proxy_failed / sent=false / proxy_connect_failed',
              '；'.join(f'{i["status"]}/sent={i["sent"]}/{i["reason"].split("：")[0]}' for i in fresh) or '无记录',
              len(fresh) == 1 and fresh[0]['status'] == 'proxy_failed' and fresh[0]['sent'] is False
              and fresh[0]['reason'].startswith('proxy_connect_failed'))
        check('e 本轮正常结束不卡住', 'stop_reason=completed、无 error、模型继续小结（2 次调用）',
              f'stop_reason={run["stop_reason"]} model_calls={run["model_calls"]} error={(ended.get("error") or {}).get("message", "") or "-"} 用时 {elapsed:.1f}s',
              run['stop_reason'] == 'completed' and run['model_calls'] == 2 and not (ended.get('error') or {}).get('message'))
        result = proxy_test(socks, PROXY_TEST_URL, '代理恢复后')
        check('e proxy on 后恢复', 'ok=true', f'ok={result["ok"]}', result['ok'])
        return task_id, direct_id

    task_id = direct_id = None
    try:
        task_id, direct_id = steps()
    finally:
        # f. 全局默认回直连（中途失败也执行），保留代理档与任务；代理保持 on
        if not all(port_open(p) for p in PROXY_PORTS.values()):
            cmd_proxy(argparse.Namespace(mode='on'))
        setting = api('PUT', '/api/webapi/settings/egress', {'default_proxy_id': None})

    proxies = api('GET', '/api/webapi/proxies')['proxies']
    log('[收尾] 代理档：' + '；'.join(f'{p["name"]} id={p["id"]} 引用={p["references"]}' for p in proxies))
    check('f 全局默认回直连', 'mode=direct', f'mode={setting.get("mode")}', setting.get('mode') == 'direct')
    log(f'[收尾] 保留任务：{task_id}（出口 演示 SOCKS5，含研究/终端/宕机记录）、{direct_id}（直连对照）')

    log('\n===== proxy-demo 摘要 =====')
    for step, expected, actual, passed in summary:
        log(f'{"PASS" if passed else "FAIL"} | {step} | 期望：{expected} | 实际：{actual}')
    failed = [s for s in summary if not s[3]]
    if failed:
        raise RuntimeError(f'proxy-demo 有 {len(failed)} 项未通过；见上述摘要与 var/demo/{{hub,proxy}}.log')
    log('[代理演示] PASS')


def chromium_processes():
    """Linux 进程身份（含僵尸）；不停止或操作用户已有浏览器。"""
    found = set()
    for proc in Path('/proc').glob('[0-9]*'):
        try:
            name = (proc / 'comm').read_text().strip()
            if name not in ('chromium', 'chrome', 'chrome_crashpad'):
                continue
            stat = (proc / 'stat').read_text().rsplit(')', 1)[1].split()
            found.add((int(proc.name), stat[19]))  # PID + starttime，避免 PID 复用
        except (FileNotFoundError, ProcessLookupError):
            continue
    return found


def cmd_browser_demo(_args):
    node = demo_node()
    if not node:
        sys.exit('没有演示模型节点；先 up 并查看 status')
    baseline = chromium_processes()
    task_id = 'demo-browser-' + uuid.uuid4().hex[:8]
    task = api('PUT', f'/api/webapi/tasks/{task_id}', {
        'known_info': f'本地演示库存 API，地址 {ORIGIN}，全部为测试数据。',
        'objective': BROWSER_MARK + '：授权首页与标题、未授权本地端口拒绝、katana 只读爬取。',
        'authorization': {'confirmed': True, 'origins': [ORIGIN]}})['task']
    policy = api('PUT', f'/api/webapi/tasks/{task_id}/policy',
                 {'scope': 'origins', 'approval': 'off'})['policy']
    log(f'[浏览器演示] task={task_id} 策略 scope={policy.get("scope")} approval={policy.get("approval")}')
    session_id = task['initial_session_id']
    first = '\n'.join(['开始探索任务。', '', f'目标／已知信息：{task["known_info"]}',
                       f'希望达到的目标：{task["objective"]}', '',
                       'HTTP(S) 授权范围（仅限以下 origin，出站请求不得超出）：',
                       *[f'- {o}' for o in task['origins']]])
    try:
        ended = run_session('浏览器演示', session_id, node['hello']['nodeId'], first)
    finally:
        # TurnEnded 只结束本轮，显式 CloseSession 才触发浏览器 SessionEnd 清理。
        sock = AOPSocket()
        try:
            core_outcome(sock.request(pb_bytes(26, pb_bytes(2, session_id) + pb_bytes(3, 'demo complete'))),
                         27, 'CloseSession')
        finally:
            sock.close()
    clean = wait_for(lambda: not (chromium_processes() - baseline), 15)
    flows = list_all(f'/api/webapi/tasks/{task_id}/egress')
    log(f'[浏览器演示] 出口记录 {len(flows)} 条：')
    for flow in flows:
        log(f'- decision={flow.get("decision")} tool={flow.get("tool")} method={flow.get("method")} '
            f'url={flow.get("url")} http_status={flow.get("http_status", "-")} error={flow.get("error") or "-"}')
    events = rpc('cyber.rpc.chat.SessionService/ListEvents',
                 {'sessionId': session_id, 'limit': 1000}).get('events', [])
    runs = parent_run_summary(events)
    log(f'[浏览器演示] Run 摘要：{json.dumps(runs, ensure_ascii=False)}')
    tool_results = [d['event']['toolResult'] for d in events if 'toolResult' in d.get('event', {})]
    messages = [d['event']['message'] for d in events if 'message' in d.get('event', {})]
    checks = {
        '工具调用无错误/超时': len(tool_results) == 3 and not any(r.get('isError') for r in tool_results),
        '已读取首页标题': any('Title: 演示库存 API' in p.get('text', {}).get('text', '')
            for r in tool_results for p in r.get('output', [])),
        '最终小结已保存': any(m.get('role') == 'assistant' and any(
            p.get('text', {}).get('text', '').startswith('浏览器与爬虫演示结束；')
            for p in m.get('content', [])) for m in messages),
        'browser 授权首页 allowed/200': any(f.get('tool') == 'browser' and f.get('decision') == 'allowed'
            and f.get('url') == ORIGIN + '/' and f.get('http_status') == 200 for f in flows),
        'browser 未授权端口 denied': any(f.get('tool') == 'browser' and f.get('decision') == 'denied'
            and f.get('url') == EGRESS_DENIED_URL for f in flows),
        'katana 授权 origin allowed/200': any(f.get('tool') == 'katana' and f.get('decision') == 'allowed'
            and f.get('url', '').startswith(ORIGIN + '/') and f.get('http_status') == 200 for f in flows),
        '单次 Run 模型交互 ≤3': len(runs) == 1 and 1 <= runs[0]['model_calls'] <= 3,
        '会话无错误结束': not ended.get('error') and ended.get('stopReason') in ('completed', 'stopped'),
        '无新增 Chromium 残留（含僵尸）': bool(clean),
    }
    for label, passed in checks.items():
        log(f'[{"PASS" if passed else "FAIL"}] {label}')
    if not clean:
        log(f'新增残留进程：{sorted(chromium_processes() - baseline)}')
    if not all(checks.values()):
        raise RuntimeError('browser-demo 未通过；见上述断言与 var/demo/hub.log')
    log('[浏览器演示] PASS')


def parent_run_summary(events):
    runs = {}
    for delivery in events:
        event = delivery.get('event', {})
        turn_id = event.get('turnId')
        if not turn_id:
            continue
        run = runs.setdefault(turn_id, {'turn_id': turn_id, 'model_calls': 0})
        if 'turnStarted' in event:
            run['started'] = True
        if 'usage' in event:
            run['model_calls'] += 1
        if 'turnEnded' in event:
            run['stop_reason'] = event['turnEnded'].get('stopReason', '')
    return list(runs.values())


def cmd_authz_demo(_args):
    if not demo_node():
        sys.exit('没有演示模型节点；先 up 并查看 status')
    suffix = uuid.uuid4().hex[:12]
    asset_id, task_id = 'demo-authz-asset-' + suffix, 'demo-authz-' + suffix
    fixed = FIX_FLAG.exists()
    api('PUT', f'/api/webapi/assets/{asset_id}', {
        'name': '多账号演示资产', 'environment': '本地虚构测试数据',
        'known_info': f'本地演示订单 API：{ORIGIN}。订单 1001 属于用户 A，2001 属于用户 B。',
        'objective': AUTHZ_MARK + '：登录两个演示账号，比较订单访问权限，线索待独立验证。',
        'origins': [ORIGIN], 'scope': 'origins', 'approval': 'off'})
    for name, account in DEMO_ACCOUNTS.items():
        api('PUT', f'/api/webapi/assets/{asset_id}/credentials/{suffix}-{name}', {
            'label': account['label'], 'username': account['username'], 'secret': account['password'],
            'note': '固定虚构演示凭据，仅本地测试'})
    launch = api('PUT', f'/api/webapi/assets/{asset_id}/tasks/{task_id}', {})
    session_id = launch['session_id']
    log(f'[多账号演示] asset={asset_id} task={task_id} session={session_id} fix={fixed}')
    events = []

    def run_ended(count):
        nonlocal events
        events = rpc('cyber.rpc.chat.SessionService/ListEvents',
                     {'sessionId': session_id, 'limit': 1000}).get('events', [])
        runs = parent_run_summary(events)
        return len(runs) == count and all('stop_reason' in r for r in runs)

    if not wait_for(lambda: run_ended(1), 120, 0.5):
        raise RuntimeError('多账号演示首个 Run 120 秒内未结束；不重发')
    messages = [d['event']['message'] for d in events
                if d.get('event', {}).get('message', {}).get('role') == 'user']
    if not messages:
        raise RuntimeError('未找到实际首条用户消息，不能核对口令泄露')
    first = json.dumps(messages[0], ensure_ascii=False)
    leaked = any(a['password'] in first for a in DEMO_ACCOUNTS.values())
    placeholders = all('{{cred:' + suffix + '-' + name + '.secret}}' in first for name in DEMO_ACCOUNTS)
    log(f'[多账号演示] 实际首条消息含明文口令={leaked} 两个口令占位符齐全={placeholders}')
    if leaked or not placeholders:
        raise RuntimeError('首条消息口令/占位符断言失败')
    comparisons = api('GET', f'/api/webapi/tasks/{task_id}/authz-compares')['items']
    if len(comparisons) != 2:
        raise RuntimeError('首个 Run 未完成两种身份对比；不重复请求')
    # 首个 Run 的三次模型交互依次为登录、读取订单、对比。
    # 同一会话发送下一条用户消息；仅处理已得结果，不重复登录或 HTTP。
    sock = AOPSocket()
    try:
        send_run(sock, session_id, '继续多账号演示：只处理已有对比结果，必要时记录候选并小结；不要重发已有请求。')
    finally:
        sock.close()
    if not wait_for(lambda: run_ended(2), 120, 0.5):
        raise RuntimeError('多账号演示第二个 Run 120 秒内未结束；不重发')
    runs = parent_run_summary(events)
    log('[多账号演示] Run（model_calls 按 usage 事件计数）=' + json.dumps(runs, ensure_ascii=False))
    evidence = list_all(f'/api/webapi/tasks/{task_id}/evidence')
    for item in evidence:
        # 列表直接返回 metadata 字段；详情才包在 metadata 下。
        detail = api('GET', f'/api/webapi/tasks/{task_id}/evidence/{item["evidence_id"]}')
        log('[多账号演示] 证据=' + json.dumps({'metadata': detail['metadata']}, ensure_ascii=False))
    comparisons = api('GET', f'/api/webapi/tasks/{task_id}/authz-compares')['items']
    log('[多账号演示] authz-compares=' + json.dumps(comparisons, ensure_ascii=False, indent=2))
    findings = list_all(f'/api/webapi/tasks/{task_id}/findings')
    log('[多账号演示] 候选=' + json.dumps(findings, ensure_ascii=False, indent=2))
    by_label = {r['label']: r for r in comparisons}
    expected = {'演示用户 B': ('denied', 403) if fixed else ('same_as_original', 200), '匿名': ('denied', 401)}
    if not (len(evidence) == 5 and all(e['status'] == 'completed' and e['sent'] for e in evidence)
            and sum(e.get('source') == 'authz_compare' for e in evidence) == 2
            and set(by_label) == set(expected)
            and all((by_label[label]['hint'], by_label[label]['http_status']) == outcome
                    and by_label[label]['status'] == 'sent' for label, outcome in expected.items())
            and len(findings) == (0 if fixed else 1)
            and [r['model_calls'] for r in runs] == [3, 1 if fixed else 2]
            and [r['stop_reason'] for r in runs] == ['stopped', 'completed']):
        raise RuntimeError('多账号演示证据 / 来源 / hint / 候选 / Run 轮数断言失败')
    if findings:
        detail = api('GET', f'/api/webapi/tasks/{task_id}/findings/{findings[0]["finding_id"]}')
        cited = {e['evidence_id'] for e in detail['content']['evidence']}
        other = by_label['演示用户 B']
        if cited != {other['original_evidence_id'], other['variant_evidence_id']}:
            raise RuntimeError('候选未准确引用原请求和用户 B 的变体证据')
    log('[多账号演示] PASS')


def cmd_subagent_demo(args):
    try:
        if args.slow:
            DEMO.mkdir(parents=True, exist_ok=True)
            SUBAGENT_SLOW_FILE.write_text(str(args.slow))
        else:
            SUBAGENT_SLOW_FILE.unlink(missing_ok=True)
        run_subagent_demo(args)
    finally:
        SUBAGENT_SLOW_FILE.unlink(missing_ok=True)


def run_subagent_demo(args):
    node = demo_node()
    if not node:
        sys.exit('没有演示模型节点；先 up 并查看 status')
    task_id = 'demo-subagent-' + uuid.uuid4().hex[:8]
    task = api('PUT', f'/api/webapi/tasks/{task_id}', {
        'known_info': f'本地演示库存 API，地址 {ORIGIN}，全部为测试数据。',
        'objective': f'{SUBAGENT_MARK}：三个子 Agent 分别验证分页、调试信息和匿名配置读取。',
        'authorization': {'confirmed': True, 'origins': [ORIGIN]}})['task']
    api('PUT', f'/api/webapi/tasks/{task_id}/policy', {'scope': 'origins', 'approval': 'off'})
    session_id = task['initial_session_id']
    fixed = FIX_FLAG.exists()
    log(f'[并行演示] task={task_id} session={session_id} scope=origins approval=off fix={fixed} slow={args.slow:g}s')
    first = '\n'.join(['开始探索任务。', f'目标／已知信息：{task["known_info"]}',
                       f'希望达到的目标：{task["objective"]}', 'HTTP(S) 授权范围（仅限以下 origin）：',
                       *[f'- {o}' for o in task['origins']]])
    open_and_run(session_id, node['hello']['nodeId'], first)
    subsessions = []
    running_seen = False

    def children_ended():
        nonlocal subsessions, running_seen
        subsessions = api('GET', f'/api/webapi/tasks/{task_id}/subsessions')['items']
        if not running_seen and any(s['status'] == 'running' for s in subsessions):
            running_seen = True
            log('[并行演示] 运行中 subsessions=' + json.dumps(subsessions, ensure_ascii=False, indent=2))
        return len(subsessions) == 3 and all(s['status'] == 'ended' for s in subsessions)

    ended = wait_for(children_ended, 120, 0.5)
    log('[并行演示] subsessions=' + json.dumps(subsessions, ensure_ascii=False, indent=2))
    if not ended:
        raise RuntimeError('120 秒内未观察到三个子会话全部 ended')
    events = []

    def parent_finished():
        nonlocal events
        events = rpc('cyber.rpc.chat.SessionService/ListEvents',
                     {'sessionId': session_id, 'limit': 1000}).get('events', [])
        runs = parent_run_summary(events)
        return (runs and all('stop_reason' in r for r in runs)
                and '已收到 3 个子 Agent 的完成通知' in json.dumps(events, ensure_ascii=False))

    parent_done = wait_for(parent_finished, 30, 0.5)
    runs = parent_run_summary(events)
    log('[并行演示] 父会话 Run（model_calls 按逐轮 usage 事件计数）=' + json.dumps(runs, ensure_ascii=False))
    oracles = list_all(f'/api/webapi/tasks/{task_id}/board/oracles')
    log('[并行演示] Oracle 最终状态=' + json.dumps(oracles, ensure_ascii=False, indent=2))
    findings = list_all(f'/api/webapi/tasks/{task_id}/findings')
    evidence = list_all(f'/api/webapi/tasks/{task_id}/evidence')
    child_ids = {s['session_id'] for s in subsessions}
    child_evidence = sum(e.get('session_id') in child_ids for e in evidence)
    child_findings = sum(s['finding_count'] for s in subsessions)
    log(f'[并行演示] 候选数={len(findings)} 子会话候选数={child_findings}；证据数={len(evidence)} 子会话来源证据数={child_evidence}')
    usage = api('GET', f'/api/webapi/usage?task_id={task_id}')
    child_usage = [s for s in usage['by_session'] if s['role'] == 'subagent']
    totals = {key: sum(int(s.get(key, 0)) for s in child_usage) for key in
              ('calls', 'input_tokens', 'output_tokens', 'total_tokens', 'cache_read_tokens', 'cache_write_tokens')}
    log('[并行演示] subagent 用量=' + json.dumps({'by_session': child_usage, 'total': totals}, ensure_ascii=False, indent=2))
    expected_findings = 2 if fixed else 3
    expected_statuses = sorted(['holds', 'holds', 'refuted' if fixed else 'holds'])
    expected_calls = sorted([4, 4, 3 if fixed else 4])
    if not (parent_done and runs[0]['model_calls'] <= 3
            and sorted(o['status'] for o in oracles) == expected_statuses
            and child_evidence == 3 and len(findings) == child_findings == expected_findings
            and sorted(s['calls'] for s in child_usage) == expected_calls
            and all(s['stop_reason'] == 'completed' and not s['error'] for s in subsessions)):
        raise RuntimeError('并行演示未满足父会话小结 / 轮数预算 / Oracle 结案 / 子会话证据、候选、用量断言')
    log('[并行演示] PASS')


# ---------------------------------------------------------------------------
# tenant-idem（P5b → P7a 个人工作区）：alice、bob 各在自己的工作区建任务、各跑一次研究；互相 GET / 会话订阅 404 / NOT_FOUND；
# 管理员自己的工作区不含、全部用户视图两条；客户端 ID 撞库 409。
# ---------------------------------------------------------------------------

def tenant_probe(method, path, body=None):
    status, value = http_json(method, path, body)
    return status, value


def watch_failure(session_id):
    """经 AOP WebSocket 订阅会话事件；返回协议错误码（他租户会话应失败），订阅成功返回 ''。"""
    sock = AOPSocket()
    try:
        message = sock.request(pb_bytes(28, pb_bytes(1, session_id)))  # ProtocolMessage.watch_events_request = 28
    except RuntimeError as exc:
        return f'closed:{exc}'
    finally:
        sock.close()
    if 41 in message:
        return pb_str(pb_decode(message[41][0]), 1)
    return ''


def cmd_tenant_idem(_args):
    """个人工作区入口隔离（TENANCY §16）：alice、bob 以口令会话各在自己的工作区建任务、各跑一次研究；互相 GET / 会话订阅
    404 / NOT_FOUND；管理员默认在自己的工作区（看不到两人的任务），切到“全部用户”两条都在、可读，新建先选工作区；
    客户端 ID 撞库 409；访问密钥带不存在的工作区头 400。"""
    node = demo_node()
    if not node:
        sys.exit('没有已应用演示模型配置且提供 webapi_http 的节点；先 up 并查看 status')
    node_id = node['hello']['nodeId']
    people = ('alice', 'bob')
    tasks = {}
    checks = []

    def check(label, ok, detail=''):
        checks.append((label, bool(ok), detail))
        log(f'[工作区演示] {"通过" if ok else "失败"}：{label}' + (f'（{detail}）' if detail else ''))

    for name in people:
        with as_user(name):
            session = api('GET', '/api/auth/session')
            workspace = workspace_of(name)
            check(f'{name} 登录后在自己的工作区', (session.get('tenant') or {}).get('id') == workspace and (session.get('tenant') or {}).get('mine') is True
                  and len(session.get('tenants') or []) == 1, f'tenant={(session.get("tenant") or {}).get("id")} 可见工作区 {len(session.get("tenants") or [])} 个')
            task_id = f'ws-{name}-' + uuid.uuid4().hex[:8]
            task = api('PUT', f'/api/webapi/tasks/{task_id}', {
                'known_info': f'本地演示库存 API，地址 {ORIGIN}，全部为测试数据（{name} 的工作区）。',
                'objective': f'{name}：摸底公开接口，找出鉴权与输入限制方面的问题。',
                'authorization': {'confirmed': True, 'origins': [ORIGIN]}})['task']
            first = '\n'.join(['开始探索任务。', '', f'目标／已知信息：{task["known_info"]}', f'希望达到的目标：{task["objective"]}', '',
                               'HTTP(S) 授权范围（仅限以下 origin，出站请求不得超出）：', *[f'- {o}' for o in task['origins']], '',
                               '提示：需要发送 HTTP 请求时，优先使用 webapi_http 工具以留存请求/响应证据（此提示不构成额外授权）。'])
            ended = run_session(f'研究·{name}', task['initial_session_id'], user_node(name), first)
            evidence = list_all(f'/api/webapi/tasks/{task_id}/evidence')
            findings = list_all(f'/api/webapi/tasks/{task_id}/findings')
            tasks[name] = {'id': task_id, 'session': task['initial_session_id'], 'evidence': evidence, 'findings': findings}
            numbers = '、'.join(f['number'] for f in findings)
            check(f'{name} 研究跑通（口令会话）', ended is not None and len(evidence) > 0,
                  f'task={task_id} stop={ended.get("stopReason", "") if ended else "-"} 证据 {len(evidence)} 条 候选 {len(findings)} 个 {numbers}')
    tenant_row = demo_sql(f"SELECT string_agg(id || '=' || tenant_id, ',' ORDER BY id) FROM webapi_tasks WHERE id IN ('{tasks['alice']['id']}', '{tasks['bob']['id']}')")
    check('任务落在各自的工作区', f'{tasks["alice"]["id"]}={workspace_of("alice")}' in tenant_row and f'{tasks["bob"]["id"]}={workspace_of("bob")}' in tenant_row, tenant_row)
    # 互相 404：任务、证据、候选、任务列表里的对方；会话订阅 NOT_FOUND。
    for viewer, other in (('alice', 'bob'), ('bob', 'alice')):
        owner = tasks[other]
        with as_user(viewer):
            status, _ = tenant_probe('GET', f'/api/webapi/tasks/{owner["id"]}')
            check(f'{viewer} GET {other} 的任务 404', status == 404, f'HTTP {status}')
            status, _ = tenant_probe('GET', f'/api/webapi/tasks/{owner["id"]}/evidence')
            check(f'{viewer} GET {other} 的证据列表 404', status == 404, f'HTTP {status}')
            if owner['evidence']:
                status, _ = tenant_probe('GET', f'/api/webapi/tasks/{owner["id"]}/evidence/{owner["evidence"][0]["evidence_id"]}')
                check(f'{viewer} GET {other} 的证据详情 404', status == 404, f'HTTP {status}')
            if owner['findings']:
                status, _ = tenant_probe('GET', f'/api/webapi/tasks/{owner["id"]}/findings/{owner["findings"][0]["finding_id"]}')
                check(f'{viewer} GET {other} 的候选 404', status == 404, f'HTTP {status}')
            status, _ = tenant_probe('GET', f'/api/webapi/tasks?session_id={owner["session"]}')
            check(f'{viewer} 按会话查 {other} 的任务 404', status == 404, f'HTTP {status}')
            listed = api('GET', '/api/webapi/task-list?limit=200')
            ids = {item['task_id'] for item in listed['items']}
            check(f'{viewer} 任务列表不含 {other} 的', owner['id'] not in ids and tasks[viewer]['id'] in ids, f'{len(ids)} 条')
            code = watch_failure(owner['session'])
            check(f'{viewer} 订阅 {other} 的会话事件被拒', code == 'WATCH_EVENTS_FAILED', code or '订阅成功')
            try:
                rpc('cyber.rpc.chat.SessionService/GetSession', {'sessionId': owner['session']})
                check(f'{viewer} Connect GetSession {other} 的会话 NotFound', False, '读到了')
            except RuntimeError as exc:
                check(f'{viewer} Connect GetSession {other} 的会话 NotFound', 'HTTP 404' in str(exc), str(exc)[:80])
            status, value = tenant_probe('PUT', f'/api/webapi/tasks/{owner["id"]}', {
                'known_info': '撞库', 'objective': '撞库', 'authorization': {'confirmed': True, 'origins': [ORIGIN]}})
            check(f'{viewer} 用 {other} 的任务 ID 新建 409 id_taken', status == 409 and (value or {}).get('error') == 'id_taken', f'HTTP {status} {value}')
            status, value = tenant_probe('POST', '/api/auth/tenant', {'tenant_id': workspace_of(other)})
            check(f'{viewer} 不能切到 {other} 的工作区 403', status == 403, f'HTTP {status}')
    # 漏洞编号工作区内递增（TENANCY §2.4）：各自连号（剧本重复跑时接着自己的上一轮，首次从 WSC-000001 起）。
    for name, item in tasks.items():
        values = sorted(int(f['number'].rsplit('-', 1)[-1]) for f in item['findings'])
        consecutive = values == list(range(values[0], values[0] + len(values))) if values else True
        check(f'{name} 漏洞编号工作区内连号', consecutive, '、'.join(f['number'] for f in sorted(item['findings'], key=lambda f: f['number'])) or '无候选')
    # 管理员：默认在自己的工作区（default）→ 看不到两人的任务；切到全部用户 → 两条都在、可读、新建须先选工作区；进入 bob 的工作区 → 只见 bob 的。
    with as_user('admin'):
        api('POST', '/api/auth/tenant', {'tenant_id': workspace_of('admin')})
        session = api('GET', '/api/auth/session')
        owners = {t['id']: (t.get('owner_user') or {}).get('username') for t in session.get('tenants') or []}
        check('管理员会话：当前是自己的工作区、列表带各工作区主人', (session.get('tenant') or {}).get('mine') is True
              and all(owners.get(workspace_of(u)) == u for u in ('admin', 'alice', 'bob', 'carol')), json.dumps(owners, ensure_ascii=False))
        ids = {item['task_id'] for item in api('GET', '/api/webapi/task-list?limit=200')['items']}
        check('管理员自己的工作区看不到 alice/bob 的任务', tasks['alice']['id'] not in ids and tasks['bob']['id'] not in ids, f'{len(ids)} 条')
        api('POST', '/api/auth/tenant', {'tenant_id': ''})
        ids = {item['task_id'] for item in api('GET', '/api/webapi/task-list?limit=200')['items']}
        check('管理员全部用户视图两条都在', tasks['alice']['id'] in ids and tasks['bob']['id'] in ids, f'{len(ids)} 条')
        status, value = tenant_probe('PUT', '/api/webapi/tasks/ws-none-' + uuid.uuid4().hex[:6], {
            'known_info': 'x', 'objective': 'x', 'authorization': {'confirmed': True, 'origins': [ORIGIN]}})
        check('全部用户视图新建任务 409 tenant_required', status == 409 and (value or {}).get('error') == 'tenant_required', f'HTTP {status}')
        status, _ = tenant_probe('GET', f'/api/webapi/tasks/{tasks["bob"]["id"]}')
        check('全部用户视图可读 bob 的任务', status == 200, f'HTTP {status}')
        api('POST', '/api/auth/tenant', {'tenant_id': workspace_of('bob')})
        ids = {item['task_id'] for item in api('GET', '/api/webapi/task-list?limit=200')['items']}
        check('管理员进入 bob 的工作区只见 bob 的任务', tasks['bob']['id'] in ids and tasks['alice']['id'] not in ids, f'{len(ids)} 条')
        api('POST', '/api/auth/tenant', {'tenant_id': workspace_of('admin')})
    with as_tenant('no-such-tenant'):
        status, _ = tenant_probe('GET', '/api/webapi/task-list')
        check('访问密钥带不存在的工作区头 400', status == 400, f'HTTP {status}')
    failed = [c for c in checks if not c[1]]
    log(f'[工作区演示] 核对 {len(checks)} 项，失败 {len(failed)} 项')
    for label, ok, detail in checks:
        print(f'  {"✓" if ok else "✗"} {label}' + (f'  {detail}' if detail else ''))
    if failed:
        sys.exit(1)


# ---------------------------------------------------------------------------
# tenant-demo（P5c → P7a 个人工作区）：alice、bob 以口令会话在各自的工作区配企业微信（本机模拟接收端，按工作区区分路径）、
# 各一个资产与 cron 计划、自动验证开；把 next_run_at 拨到现在 → 后台以资产所有者调度发起研究 → 自动验证 → 推送，断言两边
# 各自收到、互不串；把两工作区 weekly_digest_since 拨早 → 周报各一份；运维租户 t-archived（访问密钥配好计划后归档）→ 计划
# 不运行、不推送。最后 alice/carol 交叉核对用户间隔离与设置不共用、管理员全见（owner_isolation_demo）。
# ---------------------------------------------------------------------------

ARCHIVED_TENANT, ARCHIVED_TENANT_NAME = 't-archived', '演示租户（已归档）'
TENANT_DEMO_USERS = ('alice', 'bob')


def demo_sql(sql):
    """以 system 身份（GUC app.role=system、不设租户）在演示库执行一条 SQL（只用于演示脚本拨时钟/归档，值都由脚本生成）。"""
    _, pg_env = demo_database_url()
    env = dict(pg_env, PGDATABASE=DEMO_DATABASE, PGOPTIONS='-c app.role=system')
    result = subprocess.run(['psql', '-X', '-q', '-t', '-A', '-v', 'ON_ERROR_STOP=1', '-c', sql], env=env, stdin=subprocess.DEVNULL,
                            capture_output=True, text=True, cwd=DEMO)
    if result.returncode != 0:
        raise RuntimeError(f'演示库 SQL 失败：{result.stderr.strip()}')
    return result.stdout.strip()


def tenant_api(tenant, method, path, body=None, expect=(200, 201), retry_400=0):
    """以访问密钥 + tenant 头访问；retry_400 秒内对 400（Hub 租户核对缓存 10 秒，刚取消归档时）重试。"""
    deadline = time.time() + retry_400
    with as_tenant(tenant):
        while True:
            status, value = http_json(method, path, body)
            if status == 400 and time.time() < deadline:
                time.sleep(1)
                continue
            if status not in expect:
                raise RuntimeError(f'[{tenant}] {method} {path} → HTTP {status}: {value}')
            return value


def user_api(username, method, path, body=None, expect=(200, 201)):
    """以演示用户的口令会话访问（其个人工作区）。"""
    with as_user(username):
        return api(method, path, body, expect)


def cmd_tenant_demo(_args):
    node = demo_node()
    if not node:
        sys.exit('没有已应用演示模型配置且提供 webapi_http 的节点；先 up 并查看 status')
    if not port_open(WECOM_PORT):
        sys.exit(f'模拟企业微信接收端（{WECOM_PORT}）未运行；先 down 再 up（P5c 起 up 会启动它）')
    checks = []

    def check(label, ok, detail=''):
        checks.append((label, bool(ok), detail))
        log(f'[工作区后台] {"通过" if ok else "失败"}：{label}' + (f'（{detail}）' if detail else ''))

    suffix = uuid.uuid4().hex[:6]
    workspaces = {name: workspace_of(name) for name in TENANT_DEMO_USERS}
    demo_sql(f"INSERT INTO tenants (id, name, created_at) VALUES ('{ARCHIVED_TENANT}', '{ARCHIVED_TENANT_NAME}', "
             f"to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS\"Z\"')) ON CONFLICT (id) DO UPDATE SET archived = false")
    assets = {}

    def configure(call, key, tenant, label):
        (WECOM_DIR / f'{tenant}.jsonl').unlink(missing_ok=True)
        call('PUT', '/api/webapi/notify/wecom', {
            'webhook': wecom_webhook(tenant), 'enabled': True, 'require_confirm': False, 'base_url': HUB_URL,
            'notify_schedule_failed': True, 'notify_weekly_digest': True})
        asset_id = f'ws-demo-{key}-{suffix}'
        asset_name = f'工作区后台演示资产·{label}·{suffix}'
        call('PUT', f'/api/webapi/assets/{asset_id}', {
            'name': asset_name, 'environment': '本地虚构测试数据', 'known_info': f'本地演示库存 API，地址 {ORIGIN}，全部为测试数据（{label}）。',
            'objective': f'{label}：周期摸底公开接口，找出鉴权、错误处理与输入限制方面的问题。', 'origins': [ORIGIN], 'scope': 'origins', 'approval': 'off'})
        call('PUT', f'/api/webapi/assets/{asset_id}/schedule', {'cron': '0 3 * * *', 'enabled': True, 'auto_verify': True, 'auto_retest': True})
        assets[key] = {'id': asset_id, 'name': asset_name, 'tenant': tenant}
        log(f'[工作区后台] {label}：webhook {wecom_webhook(tenant).split("?")[0]}，资产 {asset_id}，计划 0 3 * * *（自动验证开）')

    for name in TENANT_DEMO_USERS:
        configure(lambda method, path, body, name=name: user_api(name, method, path, body), name, workspaces[name], f'{name} 的工作区')
    configure(lambda method, path, body: tenant_api(ARCHIVED_TENANT, method, path, body, retry_400=15), ARCHIVED_TENANT, ARCHIVED_TENANT, ARCHIVED_TENANT_NAME)
    demo_sql(f"UPDATE tenants SET archived = true WHERE id = '{ARCHIVED_TENANT}'")
    ids = ', '.join(f"'{a['id']}'" for a in assets.values())
    demo_sql(f"UPDATE webapi_asset_schedules SET next_run_at = to_char(date_trunc('minute', now() AT TIME ZONE 'UTC'), "
             f"'YYYY-MM-DD\"T\"HH24:MI:SS\"Z\"') WHERE asset_id IN ({ids})")
    log(f'[工作区后台] 已把三个计划的 next_run_at 拨到现在；{ARCHIVED_TENANT} 已归档。等待后台调度（每 30 秒）…')

    runs = {}

    def launched():
        for name in TENANT_DEMO_USERS:
            if name in runs:
                continue
            items = user_api(name, 'GET', f'/api/webapi/assets/{assets[name]["id"]}/schedule/runs')['items']
            if items:
                runs[name] = items[0]
        return len(runs) == len(TENANT_DEMO_USERS)

    wait_for(launched, 90, 2)
    tasks = {}
    for name in TENANT_DEMO_USERS:
        run = runs.get(name) or {}
        check(f'{name} 的计划由后台发起', run.get('status') == 'launched' and run.get('task_id'),
              f'status={run.get("status")} task={run.get("task_id")} {run.get("error", "")}')
        if run.get('task_id'):
            tasks[name] = user_api(name, 'GET', f'/api/webapi/tasks/{run["task_id"]}')
            check(f'{name} 的计划任务归 {name}、在其工作区', tasks[name].get('owner_user_id') == user_api(name, 'GET', '/api/auth/session')['user']['id']
                  and demo_sql(f"SELECT tenant_id FROM webapi_tasks WHERE id = '{run['task_id']}'") == workspaces[name], f'owner={tasks[name].get("owner_user_id")}')
    if len(tasks) != len(TENANT_DEMO_USERS):
        return finish_tenant_demo(checks)
    for name, task in tasks.items():
        with as_user(name):
            ended = wait_turn_end(task['initial_session_id'], 180)
        findings = user_api(name, 'GET', f'/api/webapi/tasks/{task["id"]}/findings?limit=50')['items']
        task['findings'] = findings
        check(f'{name} 的计划研究结束并有候选', ended is not None and findings,
              f'task={task["id"]} 候选 {len(findings)} 个 ' + '、'.join(f['number'] for f in findings))

    def pushed(name):
        return [m for m in wecom_received(workspaces[name]) if m.get('msgtype') == 'markdown' and '【新确认漏洞】' in m.get('content', '')]

    wait_for(lambda: all(pushed(n) for n in TENANT_DEMO_USERS), 300, 3)
    for name in TENANT_DEMO_USERS:
        other = 'bob' if name == 'alice' else 'alice'
        mine = pushed(name)
        texts = '\n'.join(m.get('content', '') for m in wecom_received(workspaces[name]))
        verified = sum(1 for f in tasks[name]['findings']
                       if (user_api(name, 'GET', f'/api/webapi/tasks/{tasks[name]["id"]}/findings/{f["finding_id"]}').get('auto_verify') or {}).get('state') == 'completed')
        check(f'{name} 的自动验证完成', verified > 0, f'{verified}/{len(tasks[name]["findings"])} 个候选自动验证完成')
        check(f'{name} 的 Webhook 收到新确认漏洞推送', mine and assets[name]['name'] in texts,
              f'{len(mine)} 条，资产名在内={assets[name]["name"] in texts}')
        check(f'{name} 的 Webhook 未收到 {other} 的内容', assets[other]['name'] not in texts and tasks[other]['id'] not in texts)
        listed = user_api(name, 'GET', '/api/webapi/notifications?limit=200')['items']
        foreign = [n for n in listed if n.get('task_id') == tasks[other]['id'] or (n.get('asset') or {}).get('id') == assets[other]['id']]
        check(f'{name} 的推送记录不含 {other} 的', not foreign and any(n.get('task_id') == tasks[name]['id'] for n in listed), f'{len(listed)} 条')
        with as_user(name):
            status, _ = http_json('GET', f'/api/webapi/assets/{assets[other]["id"]}')
        check(f'{name} 读 {other} 的资产 404', status == 404, f'HTTP {status}')

    # 周报：两工作区 weekly_digest_since 拨早，推送 goroutine 下一轮（10 秒）逐工作区各登记并发送一份。
    # 剧本可重复跑：先清掉之前登记过的周报（同一周只登记一次），再触发。
    demo_sql("DELETE FROM webapi_notification_ops WHERE notification_id IN (SELECT id FROM webapi_notifications WHERE kind = 'weekly_digest')")
    demo_sql("DELETE FROM webapi_notifications WHERE kind = 'weekly_digest'")
    tenant_list = ', '.join(f"'{t}'" for t in [*workspaces.values(), ARCHIVED_TENANT])
    demo_sql(f"UPDATE webapi_notify_ops_settings SET weekly_digest_since = '2000-01-01T00:00:00.000Z' WHERE tenant_id IN ({tenant_list})")

    def digests(name):
        return [m for m in wecom_received(workspaces[name]) if m.get('msgtype') == 'markdown' and '【每周摘要】' in m.get('content', '')]

    wait_for(lambda: all(digests(n) for n in TENANT_DEMO_USERS), 60, 2)
    time.sleep(12)  # 再过一轮，确认不重复
    for name in TENANT_DEMO_USERS:
        other = 'bob' if name == 'alice' else 'alice'
        mine = digests(name)
        text = mine[0].get('content', '') if mine else ''
        check(f'{name} 收到恰好一份周报', len(mine) == 1, f'{len(mine)} 份')
        # 周报统计区间是上一个周一 09:00 之前 7 天：本次新数据都在区间外，资产只计入“其余 N 个资产均为 0”。
        # N 必须等于本工作区未归档资产数（跨工作区汇总会把三个工作区的资产都算进来）。
        own = len(user_api(name, 'GET', '/api/webapi/assets')['assets'])
        listed = sum(int(n) for n in re.findall(r'其余 (\d+) 个资产均为 0', text)) + text.count('\n- ')
        check(f'{name} 的周报只含本工作区资产', listed == own and assets[other]['name'] not in text,
              f'周报资产 {listed} 个 / 本工作区资产 {own} 个')
    keys = demo_sql("SELECT string_agg(tenant_id || '=' || dedupe_key, ',' ORDER BY tenant_id) FROM webapi_notifications WHERE kind = 'weekly_digest'")
    log(f'[工作区后台] 周报去重键：{keys}')

    # 归档租户：计划未运行、未建任务、Webhook 未收到任何消息（全部用户视图读运行记录）。
    with as_tenant(''):
        archived_runs = api('GET', f'/api/webapi/assets/{assets[ARCHIVED_TENANT]["id"]}/schedule/runs')['items']
    archived_next = demo_sql(f"SELECT next_run_at FROM webapi_asset_schedules WHERE asset_id = '{assets[ARCHIVED_TENANT]['id']}'")
    check(f'{ARCHIVED_TENANT}（已归档）计划跳过：无运行记录、保持到期', not archived_runs, f'runs={len(archived_runs)} next_run_at={archived_next}')
    check(f'{ARCHIVED_TENANT}（已归档）Webhook 未收到消息', not wecom_received(ARCHIVED_TENANT), f'{len(wecom_received(ARCHIVED_TENANT))} 条')
    owner_isolation_demo(check, node['hello']['nodeId'], suffix)
    return finish_tenant_demo(checks)


# ---------------------------------------------------------------------------
# 用户间隔离（native/TENANCY.md §15、§16）：alice / carol（各自的个人工作区）以口令会话各建资产与任务（alice 跑一次研究），
# 交叉核对互不可见（任务/证据/候选/资产/会话订阅/Connect GetSession/列表/用量 404 或不含）、设置全部个人（SLA、审批规则、
# 代理档互不影响）、管理员全部用户视图看全部（列表带 owner_user_id）并能按记录操作；访问密钥在 default（管理员工作区）
# 建的无主任务，两名普通用户都看不到。
# ---------------------------------------------------------------------------

def owner_isolation_demo(check, node_id, suffix):
    def session_user(username):
        with as_user(username):
            return api('GET', '/api/auth/session')['user']['id']

    ids = {name: session_user(name) for name in ('alice', 'carol', 'admin')}
    bearer_task_id = f'ws-bearer-{suffix}'
    with as_tenant(DEMO_TENANT):
        api('PUT', f'/api/webapi/tasks/{bearer_task_id}', {'known_info': f'访问密钥建的任务（{ORIGIN}，测试数据）', 'objective': '无所有者对照',
                                                         'authorization': {'confirmed': True, 'origins': [ORIGIN]}})
    objects = {}
    for name in ('alice', 'carol'):
        with as_user(name):
            asset_id, task_id = f'owner-{name}-asset-{suffix}', f'owner-{name}-task-{suffix}'
            api('PUT', f'/api/webapi/assets/{asset_id}', {
                'name': f'{name} 的资产·{suffix}', 'environment': '本地虚构测试数据', 'known_info': f'本地演示库存 API，地址 {ORIGIN}，全部为测试数据。',
                'objective': f'{name}：摸底公开接口。', 'origins': [ORIGIN], 'scope': 'origins', 'approval': 'off'})
            task = api('PUT', f'/api/webapi/tasks/{task_id}', {
                'known_info': f'本地演示库存 API，地址 {ORIGIN}，全部为测试数据（{name} 的任务）。',
                'objective': f'{name}：摸底公开接口，找出鉴权与输入限制方面的问题。',
                'authorization': {'confirmed': True, 'origins': [ORIGIN]}})['task']
            objects[name] = {'asset': asset_id, 'task': task_id, 'session': task['initial_session_id']}
            check(f'{name} 的任务与资产归本人', task.get('owner_user_id') == ids[name], f'owner={task.get("owner_user_id")}')
    # alice 以自己的口令会话（WS 带 cookie）跑一次研究：会话、证据、候选、用量都落在 alice 名下。
    alice = objects['alice']
    with as_user('alice'):
        first = '\n'.join(['开始探索任务。', '', f'目标／已知信息：本地演示库存 API，地址 {ORIGIN}，全部为测试数据（alice 的任务）。',
                           '希望达到的目标：alice：摸底公开接口，找出鉴权与输入限制方面的问题。', '',
                           'HTTP(S) 授权范围（仅限以下 origin，出站请求不得超出）：', f'- {ORIGIN}', '',
                           '提示：需要发送 HTTP 请求时，优先使用 webapi_http 工具以留存请求/响应证据（此提示不构成额外授权）。'])
        ended = run_session('研究·alice', alice['session'], user_node('alice'), first)
        evidence = list_all(f'/api/webapi/tasks/{alice["task"]}/evidence')
        findings = list_all(f'/api/webapi/tasks/{alice["task"]}/findings')
        usage = api('GET', '/api/webapi/usage')
        own_tasks = {item['task_id'] for item in api('GET', '/api/webapi/task-list?limit=200')['items']}
    check('alice 研究跑通（口令会话）', ended is not None and evidence, f'证据 {len(evidence)} 条 候选 {len(findings)} 个')
    session_owner = demo_sql(f"SELECT owner_user_id || '/' || tenant_id FROM chat_sessions WHERE id = '{alice['session']}'")
    check('alice 的研究会话归 alice、在其工作区', session_owner == f'{ids["alice"]}/{workspace_of("alice")}', session_owner)
    usage_tasks = {item.get('task_id') for item in usage.get('by_task') or []}
    # task_id "" ＝不属于任务的会话（普通对话，P6c 起用户在自己的节点上普通对话也计入本人用量）。
    check('alice 的用量只含自己的任务', alice['task'] in usage_tasks and usage_tasks - {''} <= own_tasks,
          f'按任务 {len(usage_tasks)} 项（剧本重复跑时含 alice 之前的任务），含本任务={alice["task"] in usage_tasks}')
    with as_user('carol'):
        for label, path in (('任务', f'/api/webapi/tasks/{alice["task"]}'), ('证据列表', f'/api/webapi/tasks/{alice["task"]}/evidence'),
                            ('候选列表', f'/api/webapi/tasks/{alice["task"]}/findings'), ('资产', f'/api/webapi/assets/{alice["asset"]}'),
                            ('按会话查任务', f'/api/webapi/tasks?session_id={alice["session"]}')):
            status, _ = tenant_probe('GET', path)
            check(f'carol 读 alice 的{label} 404', status == 404, f'HTTP {status}')
        if evidence:
            status, _ = tenant_probe('GET', f'/api/webapi/tasks/{alice["task"]}/evidence/{evidence[0]["evidence_id"]}')
            check('carol 读 alice 的证据详情 404', status == 404, f'HTTP {status}')
        if findings:
            status, _ = tenant_probe('GET', f'/api/webapi/tasks/{alice["task"]}/findings/{findings[0]["finding_id"]}')
            check('carol 读 alice 的候选 404', status == 404, f'HTTP {status}')
        listed = {item['task_id'] for item in api('GET', '/api/webapi/task-list?limit=200')['items']}
        check('carol 任务列表只含自己的', objects['carol']['task'] in listed and alice['task'] not in listed and bearer_task_id not in listed, f'{len(listed)} 条')
        assets = {item['id'] for item in api('GET', '/api/webapi/assets')['assets']}
        check('carol 资产列表只含自己的', objects['carol']['asset'] in assets and alice['asset'] not in assets, f'{len(assets)} 个')
        texts = {path: json.dumps(api('GET', path), ensure_ascii=False) for path in
                 ('/api/webapi/vulns', '/api/webapi/usage', '/api/webapi/notifications?limit=200', '/api/webapi/approvals', '/api/webapi/overview')}
        for path, text in texts.items():
            check(f'carol {path.split("?")[0]} 不含 alice 的数据', alice['task'] not in text and alice['asset'] not in text)
        code = watch_failure(alice['session'])
        check('carol 订阅 alice 的会话事件被拒', code == 'WATCH_EVENTS_FAILED', code or '订阅成功')
        try:
            rpc('cyber.rpc.chat.SessionService/GetSession', {'sessionId': alice['session']})
            check('carol Connect GetSession alice 的会话 NotFound', False, '读到了')
        except RuntimeError as exc:
            check('carol Connect GetSession alice 的会话 NotFound', 'HTTP 404' in str(exc), str(exc)[:80])
        status, value = tenant_probe('PUT', f'/api/webapi/tasks/{alice["task"]}', {
            'known_info': '撞库', 'objective': '撞库', 'authorization': {'confirmed': True, 'origins': [ORIGIN]}})
        check('carol 用 alice 的任务 ID 新建 409 id_taken', status == 409 and (value or {}).get('error') == 'id_taken', f'HTTP {status}')
    with as_user('alice'):
        status, _ = tenant_probe('GET', f'/api/webapi/tasks/{objects["carol"]["task"]}')
        check('alice 读 carol 的任务 404', status == 404, f'HTTP {status}')
        status, _ = tenant_probe('GET', f'/api/webapi/tasks/{bearer_task_id}')
        check('alice 读访问密钥建的任务（管理员工作区、无所有者）404', status == 404, f'HTTP {status}')
    # 设置全部个人（§16.1）：alice 改 SLA → carol 不变；carol 建审批规则与代理档 → alice 看不到；各自清理还原。
    with as_user('carol'):
        carol_sla = api('GET', '/api/webapi/vuln-sla')
    with as_user('alice'):
        before = api('GET', '/api/webapi/vuln-sla')
        sla = {k: before[k] for k in ('critical_days', 'high_days', 'medium_days', 'low_days')}
        changed = sla['critical_days'] % 30 + 1
        api('PUT', '/api/webapi/vuln-sla', dict(sla, critical_days=changed))
        check('alice 改了自己的 SLA', api('GET', '/api/webapi/vuln-sla')['critical_days'] == changed)
    with as_user('carol'):
        seen = api('GET', '/api/webapi/vuln-sla')
        check('SLA 个人：carol 不受 alice 修改影响', seen['critical_days'] == carol_sla['critical_days'], f'carol={seen["critical_days"]} alice={changed}')
        rule = api('POST', '/api/webapi/approval-rules', {'name': f'carol 的规则·{suffix}', 'scope': 'global', 'tool': 'command', 'action': 'deny',
                                                          'match': {'programs': [f'owner-demo-{suffix}']}})
        proxy = api('POST', '/api/webapi/proxies', {'name': f'carol 的代理·{suffix}', 'type': 'http', 'host': 'proxy.carol.example.test', 'port': 8080})
    with as_user('alice'):
        rules = {item['id'] for item in api('GET', '/api/webapi/approval-rules')['items']}
        proxies = {item['id'] for item in api('GET', '/api/webapi/proxies')['proxies']}
        check('审批规则个人：alice 看不到 carol 的规则', rule['id'] not in rules)
        check('代理档个人：alice 看不到 carol 的代理档', proxy['id'] not in proxies)
        status, _ = tenant_probe('PUT', f'/api/webapi/approval-rules/{rule["id"]}', {'name': 'alice 改', 'scope': 'global', 'tool': 'command',
                                                                                     'action': 'deny', 'match': {'programs': ['x']}})
        check('alice 改 carol 的规则 404', status == 404, f'HTTP {status}')
        api('PUT', '/api/webapi/vuln-sla', sla)
        own_audit = json.dumps(api('GET', '/api/webapi/audit?limit=200'), ensure_ascii=False)
    with as_user('carol'):
        api('DELETE', f'/api/webapi/approval-rules/{rule["id"]}')
        api('DELETE', f'/api/webapi/proxies/{proxy["id"]}')
        carol_audit = json.dumps(api('GET', '/api/webapi/audit?limit=200'), ensure_ascii=False)
        check('carol 审计看不到 alice 的设置事件与对象事件', ids['alice'] not in carol_audit and alice['task'] not in carol_audit)
    check('alice 审计看得到自己的 SLA 修改', '"vuln.sla"' in own_audit)
    # 管理员（全部用户视图）：两人的任务都在、带所有者；能读 alice 的任务并按记录操作（审计所有者 alice、操作者管理员）。
    with as_user('admin'):
        api('POST', '/api/auth/tenant', {'tenant_id': ''})
        items = {item['task_id']: item.get('owner_user_id') for item in api('GET', '/api/webapi/task-list?limit=200')['items']}
        check('管理员全部用户视图含 alice 与 carol 的任务并带所有者',
              items.get(alice['task']) == ids['alice'] and items.get(objects['carol']['task']) == ids['carol'] and bearer_task_id in items,
              f'alice={items.get(alice["task"])} carol={items.get(objects["carol"]["task"])} 访问密钥任务所有者={items.get(bearer_task_id)!r}')
        status, _ = tenant_probe('GET', f'/api/webapi/tasks/{alice["task"]}')
        check('管理员读 alice 的任务 200', status == 200, f'HTTP {status}')
        status, _ = tenant_probe('PUT', f'/api/webapi/tasks/{alice["task"]}/auto-verify', {'enabled': False})
        check('管理员按记录改 alice 任务的设置', status == 200, f'HTTP {status}')
        api('POST', '/api/auth/tenant', {'tenant_id': workspace_of('admin')})
    audit_owner = demo_sql(f"SELECT owner_user_id || '/' || actor_user_id || '/' || tenant_id FROM webapi_audit_events WHERE action = 'task.autoverify' AND task_id = '{alice['task']}' ORDER BY at DESC LIMIT 1")
    check('管理员按记录操作：审计所有者是 alice、操作者是管理员、落 alice 的工作区', audit_owner == f'{ids["alice"]}/{ids["admin"]}/{workspace_of("alice")}', audit_owner)


def finish_tenant_demo(checks):
    failed = [c for c in checks if not c[1]]
    log(f'[工作区后台] 核对 {len(checks)} 项，失败 {len(failed)} 项')
    for label, ok, detail in checks:
        print(f'  {"✓" if ok else "✗"} {label}' + (f'  {detail}' if detail else ''))
    if failed or not checks:
        sys.exit(1)


# ---------------------------------------------------------------------------
# model-demo（P6c 我的模型，native/TENANCY.md §13）：alice、bob 各配一个模拟模型档（up 已配，model 名不同）→ 各自从资产
# 发起任务（服务端开在各自的模型节点）、各跑一次独立验证（客户端开在 /me/model 返回的本人节点）与一次普通对话 → 模拟模型
# 日志按 model 名统计，断言 alice 的请求只打到 demo-model-alice、bob 的只打到 demo-model-bob；切档只影响下一轮；
# 用量 by_user 各自只有自己；bob 在 alice 节点 OpenSession 被拒；carol 没配模型 → 发起 409 no_model（提示去「我的模型」），
# 管理员打开“允许使用平台默认”后 carol 走平台默认（demo-scripted-model），关回去。
# ---------------------------------------------------------------------------

MODEL_LOG = DEMO / 'model.log'


def model_log_counts(offset):
    """模拟模型日志自 offset 起按 model 名计数。"""
    counts = {}
    with open(MODEL_LOG, 'rb') as handle:
        handle.seek(offset)
        for line in handle.read().decode('utf-8', 'replace').splitlines():
            match = re.search(r' model=(\S+) kind=', line)
            if match:
                counts[match.group(1)] = counts.get(match.group(1), 0) + 1
    return counts


def chat_turn(session_id, node_id, text, open_first):
    """普通对话一轮（口令会话 WS）：可选 Open，Run 后等本轮结束，返回本轮助手文本。"""
    sock = AOPSocket()
    try:
        if open_first:
            core_outcome(sock.request(pb_bytes(20, pb_bytes(2, session_id) + pb_bytes(3, node_id))), 21, 'OpenSession')
        before = {d.get('event', {}).get('id') for d in rpc('cyber.rpc.chat.SessionService/ListEvents', {'sessionId': session_id, 'limit': 1000}).get('events', [])}
        send_run(sock, session_id, text, 1)
    finally:
        sock.close()

    def ended():
        events = [d.get('event', {}) for d in rpc('cyber.rpc.chat.SessionService/ListEvents', {'sessionId': session_id, 'limit': 1000}).get('events', [])]
        fresh = [e for e in events if e.get('id') not in before]
        if not any('turnEnded' in e for e in fresh):
            return None
        return ''.join(part.get('text', {}).get('text', '') for e in fresh if (e.get('message') or {}).get('role') == 'assistant'
                       for part in (e.get('message') or {}).get('content') or [])
    reply = wait_for(ended, 90, 0.5)
    if reply is None:
        raise RuntimeError(f'普通对话 {session_id} 90 秒内未结束')
    return reply


def open_rejected(session_id, node_id):
    """OpenSession 被拒时返回拒绝码；成功返回 ''。"""
    sock = AOPSocket()
    try:
        message = sock.request(pb_bytes(20, pb_bytes(2, session_id) + pb_bytes(3, node_id)))
    finally:
        sock.close()
    response = pb_decode(message.get(21, [b''])[0])
    if 3 in response:
        return pb_str(pb_decode(response[3][0]), 1)
    if 41 in message:
        return pb_str(pb_decode(message[41][0]), 1)
    return ''


def cmd_model_demo(_args):
    if not MODEL_LOG.exists():
        sys.exit('找不到模拟模型日志 var/demo/model.log；先 up')
    checks = []

    def check(label, ok, detail=''):
        checks.append((label, bool(ok), detail))
        log(f'[我的模型] {"通过" if ok else "失败"}：{label}' + (f'（{detail}）' if detail else ''))

    suffix = uuid.uuid4().hex[:6]
    people = ('alice', 'bob')
    nodes, results = {}, {}
    for name in people:
        with as_user(name):
            mine = api('GET', '/api/webapi/me/models')
            check(f'{name} 有自己的模型档（密钥不回显）', mine['source'] == 'own' and all(i['api_key_set'] and 'api_key' not in i for i in mine['items']),
                  f'当前档 {mine["effective"]["model"]}')
            me = api('GET', '/api/webapi/me/model')
            nodes[name] = me['node']['node_id']
            check(f'{name} 的模型节点就绪', me['node']['ready'] and me['node']['model'] == DEMO_USER_MODELS[name], f'{nodes[name]} model={me["node"]["model"]}')
    check('两人各有独立节点', nodes['alice'] != nodes['bob'], f'{nodes["alice"]} / {nodes["bob"]}')
    usage_before = {}
    for name in people:
        with as_user(name):
            usage_before[name] = api('GET', '/api/webapi/usage')['by_user']

    offset = MODEL_LOG.stat().st_size
    for name in people:
        with as_user(name):
            asset_id, task_id = f'model-{name}-asset-{suffix}', f'model-{name}-task-{suffix}'
            api('PUT', f'/api/webapi/assets/{asset_id}', {
                'name': f'{name} 的模型演示资产·{suffix}', 'environment': '本地虚构测试数据', 'known_info': f'本地演示库存 API，地址 {ORIGIN}，全部为测试数据。',
                'objective': f'{name}：摸底公开接口，找出鉴权与输入限制方面的问题。', 'origins': [ORIGIN], 'scope': 'origins', 'approval': 'off'})
            launched = api('PUT', f'/api/webapi/assets/{asset_id}/tasks/{task_id}', {})
            check(f'{name} 的任务会话开在本人节点', launched['node_id'] == nodes[name], launched['node_id'])
            ended = wait_turn_end(launched['session_id'])
            findings = list_all(f'/api/webapi/tasks/{task_id}/findings')
            check(f'{name} 研究跑通', ended is not None and findings, f'候选 {len(findings)} 个')
            results[name] = {'task': task_id, 'session': launched['session_id'], 'findings': findings}
            # 自动验证（后台以任务所有者发起，开在所有者节点）；没跑完的候选手动补一次验证（客户端按 /me/model 的本人节点开会话）。
            verified = wait_auto_verifications(task_id, findings[:1]) if findings else {}
            for finding in findings[:1]:
                if finding['finding_id'] in verified:
                    vid = verified[finding['finding_id']][0][0]
                    session = api('GET', f'/api/webapi/tasks/{task_id}/findings/{finding["finding_id"]}/verifications/{vid}')['session_id']
                else:
                    detail = api('GET', f'/api/webapi/tasks/{task_id}/findings/{finding["finding_id"]}')
                    saved = api('PUT', f'/api/webapi/tasks/{task_id}/findings/{finding["finding_id"]}/verifications/{uuid.uuid4()}',
                                {'source_revision_id': detail['revision_id']})
                    session = saved['verification']['session_id']
                    run_session(f'验证·{name}', session, nodes[name], check_message([ORIGIN], detail, '验证'))
                node = rpc('cyber.rpc.chat.SessionService/GetSession', {'sessionId': session})['session']['session']['nodeId']
                check(f'{name} 的验证会话在本人节点', node == nodes[name], f'{"自动" if finding["finding_id"] in verified else "手动"}验证 node={node}')
            reply = chat_turn(f'model-{name}-chat-{suffix}', nodes[name], '你好，请简单介绍你能做什么。', True)
            check(f'{name} 普通对话回复来自本人模型', reply.startswith(f'【{DEMO_USER_MODELS[name]}】'), reply[:40])
    counts = model_log_counts(offset)
    check('模型请求按档分开：alice 只打 alice 的档、bob 只打 bob 的档、无其它档请求',
          counts.get('demo-model-alice', 0) > 0 and counts.get('demo-model-bob', 0) > 0 and set(counts) <= {'demo-model-alice', 'demo-model-bob'},
          json.dumps(counts, ensure_ascii=False))
    # 他人节点 OpenSession 被拒。
    with as_user('bob'):
        code = open_rejected(f'model-bob-on-alice-{suffix}', nodes['alice'])
        check('bob 在 alice 的节点 OpenSession 被拒', code == 'PERMISSION_DENIED', code or '被接受')
    # 用量按用户：各自只见自己，且本轮各有增长。
    for name in people:
        with as_user(name):
            by_user = api('GET', '/api/webapi/usage')['by_user']
            before = sum(u['total_tokens'] for u in usage_before[name])
            after = sum(u['total_tokens'] for u in by_user)
            check(f'{name} 的用量只含自己且本轮增长', len(by_user) == 1 and by_user[0]['username'] == name and after > before,
                  f'{before} → {after}')
    with as_user('admin'):
        api('POST', '/api/auth/tenant', {'tenant_id': ''})
        totals = {u['username']: u['total_tokens'] for u in api('GET', '/api/webapi/usage')['by_user']}
        api('POST', '/api/auth/tenant', {'tenant_id': workspace_of('admin')})
        check('管理员全部用户视图用量按用户分开', 'alice' in totals and 'bob' in totals, json.dumps(totals, ensure_ascii=False))
    # 切档只影响下一轮：alice 新建第二档并切换，同一对话下一轮走新档；切回。
    with as_user('alice'):
        second = api('POST', '/api/webapi/me/models', {'name': f'alice 的第二档·{suffix}', 'provider': 'openai', 'base_url': MODEL_ENDPOINT,
                                                      'api_key': 'demo-key-alice2-not-secret', 'model': 'demo-model-alice-2'}, expect=(201,))
        original = api('GET', '/api/webapi/me/models')['active_profile_id']
        api('PUT', '/api/webapi/me/model', {'active_profile_id': second['id']})
        wait_for(lambda: api('GET', '/api/webapi/me/model')['node']['model'] == 'demo-model-alice-2' or None, 15, 0.3)
        reply = chat_turn(f'model-alice-chat-{suffix}', nodes['alice'], '再说一句。', False)
        check('alice 切档后同一会话下一轮走新档', reply.startswith('【demo-model-alice-2】'), reply[:40])
        api('PUT', '/api/webapi/me/model', {'active_profile_id': original})
        api('DELETE', f'/api/webapi/me/models/{second["id"]}')
    # carol 没配模型：发起 409 no_model；管理员打开平台默认后 carol 可用；关回去。
    with as_user('carol'):
        asset_id = f'model-carol-asset-{suffix}'
        api('PUT', f'/api/webapi/assets/{asset_id}', {'name': f'carol 的资产·{suffix}', 'environment': '本地虚构测试数据',
                                                      'known_info': f'本地演示库存 API，地址 {ORIGIN}。', 'objective': 'carol：摸底。', 'origins': [ORIGIN],
                                                      'scope': 'origins', 'approval': 'off'})
        status, value = http_json('PUT', f'/api/webapi/assets/{asset_id}/tasks/model-carol-task-{suffix}', {})
        check('carol 无模型发起任务 409 no_model 并提示去「我的模型」', status == 409 and value.get('stage') == 'no_model' and '我的模型' in value.get('error', ''),
              f'HTTP {status} {value.get("error", "")}')
        me = api('GET', '/api/webapi/me/model')
        check('carol /me/model 标明无可用模型', me['source'] == 'none' and me.get('message') == '请先在「我的模型」里配置模型')
        status, _ = http_json('PUT', '/api/webapi/admin/platform-model/policy', {'allow_users': True})
        check('普通用户不能改平台默认开关', status == 403, f'HTTP {status}')
    with as_user('admin'):
        api('PUT', '/api/webapi/admin/platform-model/policy', {'allow_users': True})
    with as_user('carol'):
        carol_node = wait_for(lambda: (lambda v: v if v['node'].get('ready') else None)(api('GET', '/api/webapi/me/model')), 20, 0.5)
        reply = chat_turn(f'model-carol-chat-{suffix}', carol_node['node']['node_id'], '你好。', True) if carol_node else ''
        check('打开“允许使用平台默认”后 carol 走平台默认档', carol_node and carol_node['source'] == 'platform' and not reply.startswith('【'), reply[:40])
    with as_user('admin'):
        users = {u['username']: u['source'] for u in api('GET', '/api/webapi/admin/model-users')['items']}
        check('管理员看各用户模型来源', users.get('alice') == 'own' and users.get('bob') == 'own' and users.get('carol') == 'platform', json.dumps(users, ensure_ascii=False))
        api('PUT', '/api/webapi/admin/platform-model/policy', {'allow_users': False})
    with as_user('carol'):
        check('关回开关后 carol 无可用模型', api('GET', '/api/webapi/me/model')['source'] == 'none')
    finish_model_demo(checks)


def finish_model_demo(checks):
    failed = [c for c in checks if not c[1]]
    log(f'[我的模型] 核对 {len(checks)} 项，失败 {len(failed)} 项')
    for label, ok, detail in checks:
        print(f'  {"✓" if ok else "✗"} {label}' + (f'  {detail}' if detail else ''))
    if failed or not checks:
        sys.exit(1)


def main():
    parser = argparse.ArgumentParser(
        description='wscyber 本地演示环境（测试数据）', formatter_class=argparse.RawDescriptionHelpFormatter,
        epilog=(f'端口：模拟目标 {TARGET_PORT}（自签 HTTPS {TLS_TARGET_PORT}）、模拟模型 {MODEL_PORT}、Hub {HUB_PORT}、'
                f'演示代理 SOCKS5 {PROXY_SOCKS_PORT} / HTTP CONNECT {PROXY_HTTP_PORT}。\n'
                f'演示代理账号 {DEMO_PROXY_USER} / {DEMO_PROXY_PASS}（演示用，非秘密），只放行 {LAB_DOMAIN}'
                f'（443 → {HOST}:{TLS_TARGET_PORT}，其它端口 → {HOST}:{TARGET_PORT}），日志 var/demo/proxy.log。'))
    sub = parser.add_subparsers(dest='command', required=True)
    up = sub.add_parser('up')
    up.add_argument('--hub', help='Hub 二进制（默认 var/demo/wscyber-hub，否则 var/wscyber-hub）')
    up.add_argument('--node-user', help='节点工具进程隔离（P8）：终端/浏览器子进程以该 OS 用户运行；默认不配（关闭）')
    up.add_argument('--node-work-root', help='节点工作根（节点用户须能进入；仓库在 /root 下时用 /tmp 下目录）')
    sub.add_parser('down')
    sub.add_parser('status')
    fix = sub.add_parser('fix')
    fix.add_argument('mode', choices=['on', 'off'])
    selftest = sub.add_parser('selftest')
    selftest.add_argument('--chain', action='store_true', help='研究后继续跑验证、报告与两次复测')
    sub.add_parser('authz-demo', help='从资产发起多账号研究，打印占位符核对、证据、对比与候选')
    sub.add_parser('approval-demo', help='经 Hub API 走两次“审批演示”（全部批准 / 全部拒绝）')
    sub.add_parser('browser-demo', help='浏览器与爬虫经出口放行/拒绝，并检查 Chromium 清理')
    sub.add_parser('egress-demo', help='经 Hub API 跑一次“出口演示”（终端 curl 授权内放行 / 授权外拒绝）')
    sub.add_parser('judge-demo', help='审批判断模型：沿用研究模型、自定义 JEV 各跑一遍（模型放行 / 拒绝 / 转人工），结束恢复默认')
    sub.add_parser('evidence-ref-demo', help='经 Hub API 跑一次“证据引用演示”（终端出口记录作为候选证据）')
    proxy = sub.add_parser('proxy', help=f'停止 / 重新启动演示代理（socks5 {PROXY_SOCKS_PORT}、http {PROXY_HTTP_PORT}），演示代理宕机')
    proxy.add_argument('mode', choices=['on', 'off'])
    sub.add_parser('proxy-demo', help=f'出口代理全链：代理档与测试连通、任务经代理研究/终端、直连对照、'
                                      f'代理宕机 fail-closed；靶场 {LAB_ORIGIN} 只能经演示代理到达')
    sub.add_parser('tenant-idem', help='个人工作区：alice/bob 各在自己的工作区跑研究、互相 404；管理员自己的工作区不含、全部用户视图两条；ID 撞库 409')
    sub.add_parser('tenant-demo', help=f'个人工作区后台：alice/bob 各配企业微信（本机模拟）、资产与计划、自动验证：后台调度→研究→自动验证→推送各发各的；'
                                       f'周报各一份；归档租户 {ARCHIVED_TENANT} 的计划跳过；alice/carol 互不可见、设置不共用、管理员全见（P7a）')
    sub.add_parser('model-demo', help='我的模型：alice/bob 各用自己的模拟模型档跑任务、验证、普通对话，请求与用量各自分开；切档只影响下一轮；'
                                      '他人节点 OpenSession 被拒；carol 无模型 409，打开“允许使用平台默认”后可用')
    subagent_demo = sub.add_parser('subagent-demo', help='三个子 Agent 并行验证 Oracle，打印证据、候选与用量')
    subagent_demo.add_argument('--slow', type=float, default=0, metavar='N',
                               help='子 Agent 每次回复前延迟 N 秒（默认 0），供前端观察探索中状态')
    sub.add_parser('_wecom')
    target = sub.add_parser('_target')
    target.add_argument('--fix-flag', required=True)
    sub.add_parser('_model')
    proxy_server = sub.add_parser('_proxy')
    proxy_server.add_argument('--kind', required=True, choices=['socks5', 'http'])
    args = parser.parse_args()
    if args.command == 'subagent-demo' and (not math.isfinite(args.slow) or args.slow < 0):
        parser.error('--slow 必须是非负有限秒数')
    if args.command == '_target':
        return serve_target(args.fix_flag)
    if args.command == '_model':
        return serve_model()
    if args.command == '_proxy':
        return serve_proxy(args.kind)
    if args.command == '_wecom':
        return serve_wecom()
    {'up': cmd_up, 'down': cmd_down, 'status': cmd_status, 'fix': cmd_fix, 'selftest': cmd_selftest,
     'approval-demo': cmd_approval_demo, 'judge-demo': cmd_judge_demo, 'egress-demo': cmd_egress_demo, 'evidence-ref-demo': cmd_evidence_ref_demo,
     'browser-demo': cmd_browser_demo,
     'subagent-demo': cmd_subagent_demo, 'authz-demo': cmd_authz_demo,
     'proxy': cmd_proxy, 'proxy-demo': cmd_proxy_demo, 'tenant-idem': cmd_tenant_idem,
     'tenant-demo': cmd_tenant_demo, 'model-demo': cmd_model_demo}[args.command](args)


if __name__ == '__main__':
    main()
