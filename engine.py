"""Muse 生成引擎：用真实网页会话驱动 muse.ai 完成生图/生视频。

已验证流程：
  注入 cookie -> 打开 https://muse.ai/ -> 定位 textarea(placeholder=消息)
  -> Input.insertText 填入 -> 点「发送」
  -> 等待新的附件容器 [data-testid^=hatch-chat-attachment-presentation-]
  -> 从该容器内的 img/video 取 blob 字节 -> 落盘
"""
from __future__ import annotations

import base64
import binascii
import copy
import hashlib
import http.client
import ipaddress
import mimetypes

mimetypes.add_type("image/webp", ".webp")
mimetypes.add_type("image/avif", ".avif")
import math
import urllib.error
import urllib.parse
import urllib.request
import json
import logging
import os
import re
import shutil
import struct
import socket
import subprocess
import tempfile
import threading
import time
import uuid
import unicodedata

from cdp import CDP, http_json
from proxy import HTTPProxyRelay, request_proxy_context

log = logging.getLogger("muse2api")

ATT_SEL = '[data-testid^="hatch-chat-attachment-presentation-"]'
# 参考素材上限对齐 muse.ai 网页端（maxFilesPerUpload=10 / maxFileSize=40 MiB /
# maxVideoDurationSeconds=120）。常量名沿用 *_IMAGES，但统计的是全部素材。
MAX_REFERENCE_IMAGES = 10
MAX_REFERENCE_IMAGE_BYTES = 40 * 1024 * 1024
MAX_REFERENCE_TOTAL_BYTES = 100 * 1024 * 1024
MAX_REFERENCE_VIDEO_SECONDS = 120
_MIB = 1024 * 1024

# 允许上传到 muse 输入框的素材类型 -> 落盘扩展名。
# 图片/视频/文档取自 muse 前端白名单；音频不在白名单里，但输入框接受，
# 且实测模型能读出 wav 的内容，所以一并放开。
REFERENCE_MIME_EXT = {
    "image/jpeg": ".jpg", "image/png": ".png", "image/gif": ".gif",
    "image/webp": ".webp", "image/heic": ".heic", "image/heif": ".heif",
    "image/avif": ".avif",
    "video/mp4": ".mp4", "video/quicktime": ".mov", "video/webm": ".webm",
    "video/3gpp": ".3gp",
    "audio/mpeg": ".mp3", "audio/wav": ".wav", "audio/mp4": ".m4a",
    "audio/ogg": ".ogg", "audio/flac": ".flac", "audio/aac": ".aac",
    "audio/opus": ".opus",
    "application/pdf": ".pdf", "application/msword": ".doc",
    "application/vnd.openxmlformats-officedocument.wordprocessingml.document": ".docx",
}
_MIME_ALIASES = {
    "image/jpg": "image/jpeg", "image/pjpeg": "image/jpeg",
    "video/x-m4v": "video/mp4", "video/mov": "video/quicktime",
    "audio/mp3": "audio/mpeg", "audio/x-mp3": "audio/mpeg", "audio/mpeg3": "audio/mpeg",
    "audio/x-wav": "audio/wav", "audio/wave": "audio/wav", "audio/vnd.wave": "audio/wav",
    "audio/x-m4a": "audio/mp4", "audio/m4a": "audio/mp4", "audio/x-flac": "audio/flac",
    "audio/x-aac": "audio/aac", "audio/aacp": "audio/aac",
}
# 这些声明类型不可信，按文件头识别
_GENERIC_MIMES = {"", "application/octet-stream", "binary/octet-stream",
                  "application/binary", "application/unknown"}


def reference_kind(mime: str) -> str:
    """image / video / audio / document。"""
    head = (mime or "").split("/", 1)[0]
    return head if head in ("image", "video", "audio") else "document"


def _sniff_mime(data: bytes) -> str | None:
    """按文件头识别素材类型；识别不了返回 None。"""
    if data.startswith(b"\x89PNG\r\n\x1a\n"):
        return "image/png"
    if data.startswith(b"\xff\xd8\xff"):
        return "image/jpeg"
    if data.startswith((b"GIF87a", b"GIF89a")):
        return "image/gif"
    if data[:4] == b"RIFF" and data[8:12] == b"WEBP":
        return "image/webp"
    if data[:4] == b"RIFF" and data[8:12] == b"WAVE":
        return "audio/wav"
    if data[4:8] == b"ftyp":
        brand = data[8:12]
        if brand == b"qt  ":
            return "video/quicktime"
        if brand in (b"M4A ", b"M4B "):
            return "audio/mp4"
        if brand in (b"heic", b"heix", b"hevc", b"heim", b"heis"):
            return "image/heic"
        if brand in (b"mif1", b"msf1", b"heif"):
            return "image/heif"
        if brand in (b"avif", b"avis"):
            return "image/avif"
        if brand.startswith(b"3g"):
            return "video/3gpp"
        return "video/mp4"
    if data.startswith(b"\x1a\x45\xdf\xa3"):
        return "video/webm"
    if data.startswith(b"ID3") or data[:2] in (b"\xff\xfb", b"\xff\xf3", b"\xff\xf2"):
        return "audio/mpeg"
    if data[:2] in (b"\xff\xf1", b"\xff\xf9"):
        return "audio/aac"
    if data.startswith(b"OggS"):
        return "audio/opus" if b"OpusHead" in data[:64] else "audio/ogg"
    if data.startswith(b"fLaC"):
        return "audio/flac"
    if data.startswith(b"%PDF"):
        return "application/pdf"
    return None


def _mp4_duration(data: bytes) -> float | None:
    """读 mp4/mov 的 moov/mvhd 时长（秒）；解析不了返回 None。"""
    def boxes(start: int, end: int):
        pos = start
        while pos + 8 <= end:
            size = int.from_bytes(data[pos:pos + 4], "big")
            kind = data[pos + 4:pos + 8]
            header = 8
            if size == 1 and pos + 16 <= end:
                size = int.from_bytes(data[pos + 8:pos + 16], "big")
                header = 16
            elif size == 0:
                size = end - pos
            if size < header or pos + size > end:
                return
            yield kind, pos + header, pos + size
            pos += size

    for kind, body, end in boxes(0, len(data)):
        if kind != b"moov":
            continue
        for sub, sbody, send in boxes(body, end):
            if sub != b"mvhd" or send - sbody < 20:
                continue
            if data[sbody] == 1:
                if send - sbody < 32:
                    return None
                scale = int.from_bytes(data[sbody + 20:sbody + 24], "big")
                duration = int.from_bytes(data[sbody + 24:sbody + 32], "big")
            else:
                scale = int.from_bytes(data[sbody + 12:sbody + 16], "big")
                duration = int.from_bytes(data[sbody + 16:sbody + 20], "big")
            return duration / scale if scale else None
    return None


def _webm_duration(data: bytes) -> float | None:
    """Read EBML Segment/Info duration; unknown or malformed metadata fails closed."""
    def vint(pos, end, keep_marker=False):
        if pos >= end or not data[pos]:
            raise ValueError("invalid EBML integer")
        width = 1
        while width <= 8 and not (data[pos] & (0x80 >> (width - 1))):
            width += 1
        if width > 8 or pos + width > end:
            raise ValueError("truncated EBML integer")
        value = int.from_bytes(data[pos:pos + width], "big")
        if not keep_marker:
            value &= (1 << (7 * width)) - 1
            if value == (1 << (7 * width)) - 1:
                value = None
        return value, pos + width

    def elements(start, end):
        while start < end:
            tag, pos = vint(start, end, True)
            size, body = vint(pos, end)
            stop = end if size is None else body + size
            if stop > end or stop <= start:
                raise ValueError("invalid EBML element size")
            yield tag, body, stop
            start = stop

    try:
        for tag, body, end in elements(0, len(data)):
            if tag != 0x18538067:  # Segment
                continue
            for tag, body, end in elements(body, end):
                if tag != 0x1549A966:  # Info
                    continue
                scale, duration = 1000000, None
                for tag, body, end in elements(body, end):
                    if tag == 0x2AD7B1 and 0 < end - body <= 8:
                        scale = int.from_bytes(data[body:end], "big")
                    elif tag == 0x4489 and end - body in (4, 8):
                        duration = struct.unpack(">f" if end - body == 4 else ">d", data[body:end])[0]
                return duration * scale / 1e9 if duration is not None and scale else None
    except (ValueError, struct.error):
        return None
    return None


# 决定账号生死的核心 cookie（缺失或过期 = 会话失效）
# hatch_sess 是登录凭据；hatch_vml 可由工作区签发，缺少不阻止导入
ESSENTIAL_COOKIES = ("hatch_sess",)


class MuseAuthError(RuntimeError):
    pass


class MuseGenerationError(RuntimeError):
    pass


class MuseProxyError(MuseGenerationError):
    """The account's configured proxy failed; this is not Cookie invalidation."""


class MuseSessionUnavailable(MuseGenerationError):
    """/api/session returned 200 without an assigned workspace.

    muse.ai may rotate hatch_sess / hatch_gw in that same response and revoke the old
    values, so the merged cookies are carried here and callers must keep using them.
    """

    def __init__(self, message: str, cookies: dict | None = None,
                 cookies_exp: dict | None = None, rotated: bool = False):
        super().__init__(message)
        self.cookies = cookies or {}
        self.cookies_exp = cookies_exp or {}
        self.rotated = rotated


class MuseModelRefusalError(MuseGenerationError):
    """Muse completed the turn with text instead of the requested media."""


class MuseServiceBusyError(MuseGenerationError):
    """Muse's own media backend reported a temporary outage (overload / HTTP 503).

    Unlike a refusal this says nothing about the prompt or the account, so the
    generation is retried after a short pause while the time budget allows.
    """


class RefImageSafetyError(MuseGenerationError):
    """A reference image source is forbidden by the configured input policy."""


class _RefImageHTTPHandler(urllib.request.HTTPHandler, urllib.request.HTTPSHandler):
    def __init__(self, address: str):
        super().__init__()
        self.address = address

    def _connection(self, host, connection_type, **kwargs):
        connection = connection_type(host, **kwargs)

        def create_connection(address, timeout, source_address):
            return socket.create_connection((self.address, address[1]), timeout, source_address)

        # Keep the original host for Host, TLS SNI and certificate validation;
        # only the socket destination is pinned to the checked address.
        connection._create_connection = create_connection
        return connection

    def http_open(self, req):
        return self.do_open(lambda host, **kw: self._connection(
            host, http.client.HTTPConnection, **kw), req)

    def https_open(self, req):
        return self.do_open(lambda host, **kw: self._connection(
            host, http.client.HTTPSConnection, **kw), req)


class _NoRefImageRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def _open_public_ref_image(url: str):
    """Open one public HTTP(S) URL with DNS rebinding and redirect checks."""
    for _ in range(11):
        parsed = urllib.parse.urlsplit(url)
        if parsed.scheme not in ("http", "https") or not parsed.hostname:
            raise RefImageSafetyError("参考图重定向仅允许有效的 http(s) URL")
        port = parsed.port or (443 if parsed.scheme == "https" else 80)
        addresses = socket.getaddrinfo(parsed.hostname, port, type=socket.SOCK_STREAM)
        checked = []
        for address in addresses:
            ip = ipaddress.ip_address(address[4][0])
            if isinstance(ip, ipaddress.IPv6Address) and ip.ipv4_mapped is not None:
                ip = ip.ipv4_mapped
            if not ip.is_global:
                raise RefImageSafetyError(
                    "参考图地址被拒绝：仅允许公网地址；如确需私网抓取，请显式设置 "
                    "MUSE2API_REF_IMAGE_PRIVATE_FETCH=1")
            checked.append(str(ip))
        if not checked:
            raise urllib.error.URLError("参考图域名未解析到地址")
        opener = urllib.request.build_opener(
            urllib.request.ProxyHandler({}), _NoRefImageRedirect(),
            _RefImageHTTPHandler(checked[0]))
        req = urllib.request.Request(url, headers={"User-Agent": "Mozilla/5.0"})
        try:
            return opener.open(req, timeout=20)
        except urllib.error.HTTPError as exc:
            location = exc.headers.get("Location")
            if exc.code not in (301, 302, 303, 307, 308) or not location:
                raise
            exc.close()
            url = urllib.parse.urljoin(url, location)
    raise urllib.error.URLError("参考图重定向次数过多")


class MuseEngine:
    def __init__(self, cfg):
        self.cfg = cfg
        self.proc: subprocess.Popen | None = None
        self.browser: CDP | None = None
        self._local = threading.local()
        self._start_lock = threading.Lock()
        self._active_contexts: set[str] = set()
        self._contexts_lock = threading.Lock()
        self._proxy_relays: set[HTTPProxyRelay] = set()
        self._download_dirs: set[str] = set()
        self.proxy_resolver = None
        self._last_http_renew: dict[str, float] = {}
        self._log = None
        os.makedirs(cfg.profile_dir, exist_ok=True)

    def _ensure_local(self):
        local = getattr(self, "_local", None)
        if local is None:
            local = threading.local()
            self._local = local
        return local

    @property
    def page(self) -> CDP | None:
        return getattr(self._ensure_local(), "page", None)

    @page.setter
    def page(self, val: CDP | None):
        self._ensure_local().page = val

    @property
    def current_acc_id(self) -> str | None:
        return getattr(self._ensure_local(), "current_acc_id", None)

    @current_acc_id.setter
    def current_acc_id(self, val: str | None):
        self._ensure_local().current_acc_id = val

    @property
    def current_context_id(self) -> str | None:
        return getattr(self._ensure_local(), "current_context_id", None)

    @current_context_id.setter
    def current_context_id(self, val: str | None):
        self._ensure_local().current_context_id = val

    # ---------------- 浏览器生命周期 ----------------
    def _debug_url(self):
        return f"http://127.0.0.1:{self.cfg.cdp_port}/json/version"

    def start(self):
        with self._start_lock:
            if self.proc and self.proc.poll() is None and self.browser:
                return
            env = dict(os.environ)
            env.setdefault("HOME", self.cfg.home_dir)
            env["PATH"] = (self.cfg.extra_path + os.pathsep + env.get("PATH", "")) if self.cfg.extra_path else env.get("PATH", "")
            args = [
                self.cfg.chromium,
                "--headless=new", "--no-sandbox", "--disable-gpu",
                "--disable-dev-shm-usage", "--disable-background-networking",
                "--no-first-run", "--no-default-browser-check",
                "--autoplay-policy=no-user-gesture-required",
                "--window-size=1440,2400",
                f"--remote-debugging-port={self.cfg.cdp_port}",
                "--remote-allow-origins=*",
                f"--user-data-dir={self.cfg.profile_dir}",
                "about:blank",
            ]
            # 尝试复用已有健康 CDP
            if not self.proc:
                try:
                    v = http_json(self._debug_url(), timeout=1)
                    if v and "webSocketDebuggerUrl" in v:
                        self.browser = CDP(v["webSocketDebuggerUrl"], timeout=180)
                        return
                except Exception:
                    pass

            # 清理残留锁
            for lock_name in ("SingletonLock", "SingletonSocket", "SingletonCookie"):
                lp = os.path.join(self.cfg.profile_dir, lock_name)
                if os.path.exists(lp) or os.path.islink(lp):
                    try:
                        os.unlink(lp)
                    except Exception:
                        pass

            if self.proc is not None or getattr(self, "_log", None) is not None:
                self._reap_proc()

            os.makedirs(self.cfg.data_dir, exist_ok=True)
            self._log = open(os.path.join(self.cfg.data_dir, "chromium.log"), "ab", buffering=0)
            cwd_dir = self.cfg.home_dir if (self.cfg.home_dir and os.path.isdir(self.cfg.home_dir)) else None
            self.proc = subprocess.Popen(args, stdout=self._log, stderr=subprocess.STDOUT,
                                         env=env, cwd=cwd_dir)
            last = None
            for _ in range(90):
                try:
                    v = http_json(self._debug_url(), timeout=2)
                    self.browser = CDP(v["webSocketDebuggerUrl"], timeout=180)
                    return
                except Exception as exc:  # noqa: BLE001
                    last = exc
                    time.sleep(1)
            self._reap_proc()
            raise MuseGenerationError(f"Chromium 启动失败: {last}")

    def _reap_proc(self, terminate_timeout: float = 10, kill_timeout: float = 5):
        proc = self.proc
        self.proc = None
        if proc is not None and proc.poll() is None:
            try:
                proc.terminate()
                proc.wait(timeout=terminate_timeout)
            except Exception:  # noqa: BLE001
                try:
                    proc.kill()
                except Exception:  # noqa: BLE001
                    pass
                try:
                    proc.wait(timeout=kill_timeout)
                except Exception:  # noqa: BLE001
                    pass
        log_f = getattr(self, "_log", None)
        self._log = None
        if log_f is not None:
            try:
                log_f.close()
            except Exception:  # noqa: BLE001
                pass

    def stop(self):
        with self._start_lock:
            self._close_page()
            if self.browser:
                with self._contexts_lock:
                    for ctx_id in list(self._active_contexts):
                        try:
                            self.browser.send("Target.disposeBrowserContext", {"browserContextId": ctx_id})
                        except Exception:
                            pass
                    self._active_contexts.clear()
                try:
                    self.browser.close()
                except Exception:
                    pass
                self.browser = None
            self._reap_proc()
            with self._contexts_lock:
                relays = list(self._proxy_relays)
                self._proxy_relays.clear()
            for relay in relays:
                relay.close()
            with self._contexts_lock:
                download_dirs = list(self._download_dirs)
                self._download_dirs.clear()
            for directory in download_dirs:
                shutil.rmtree(directory, ignore_errors=True)

    # ---------------- 页面 ----------------
    @property
    def download_dir(self) -> str:
        return getattr(self._ensure_local(), "download_dir", None) or self.cfg.download_dir

    def _new_download_dir(self) -> str:
        os.makedirs(self.cfg.download_dir, exist_ok=True)
        directory = tempfile.mkdtemp(prefix="context-", dir=self.cfg.download_dir)
        self._ensure_local().download_dir = directory
        with self._contexts_lock:
            self._download_dirs.add(directory)
        return directory

    def _close_page(self):
        """关闭当前线程专属的页面并销毁隔离的 BrowserContext，彻底释放内存与 Session。"""
        p = self.page
        ctx_id = self.current_context_id
        if p:
            try:
                p.close()
            except Exception:
                pass
            self.page = None
        if ctx_id and self.browser:
            try:
                self.browser.send("Target.disposeBrowserContext", {"browserContextId": ctx_id})
            except Exception:
                pass
            with self._contexts_lock:
                self._active_contexts.discard(ctx_id)
            self.current_context_id = None
        self.current_acc_id = None
        local = self._ensure_local()
        relay = getattr(local, "proxy_relay", None)
        if relay:
            relay.close()
            with self._contexts_lock:
                self._proxy_relays.discard(relay)
            local.proxy_relay = None
        local.proxy_config = None
        directory = getattr(local, "download_dir", None)
        if directory:
            shutil.rmtree(directory, ignore_errors=True)
            with self._contexts_lock:
                self._download_dirs.discard(directory)
            local.download_dir = None

    def _open_page(self, proxy: dict | None = None):
        """Create an isolated account context; never fall back to shared cookies."""
        if not self.browser:
            error = MuseProxyError if proxy else MuseGenerationError
            raise error("浏览器未连接，无法创建独立账号会话；未回退共享标签页")
        page = None
        try:
            if proxy:
                relay = HTTPProxyRelay(proxy)
                self._ensure_local().proxy_relay = relay
                with self._contexts_lock:
                    self._proxy_relays.add(relay)
                res = self.browser.send("Target.createBrowserContext", {
                    "proxyServer": relay.url,
                    "proxyBypassList": "<-loopback>",
                })
            else:
                res = self.browser.send("Target.createBrowserContext")
            ctx_id = res.get("result", {}).get("browserContextId")
            if not ctx_id:
                raise MuseGenerationError("Chromium 未返回独立上下文 ID")
            self.current_context_id = ctx_id
            with self._contexts_lock:
                self._active_contexts.add(ctx_id)
            t_res = self.browser.send("Target.createTarget", {
                "url": "about:blank", "browserContextId": ctx_id,
            })
            target_id = t_res.get("result", {}).get("targetId")
            if not target_id:
                raise MuseGenerationError("Chromium 未返回独立页面 ID")
            ws_url = f"ws://127.0.0.1:{self.cfg.cdp_port}/devtools/page/{target_id}"
            page = CDP(ws_url, timeout=180)
            page.send("Network.enable")
            page.send("Page.enable")
            page.send("Runtime.enable")
            page.send("Browser.setDownloadBehavior", {
                "behavior": "allow", "downloadPath": self._new_download_dir(),
                "browserContextId": ctx_id,
            })
            return page
        except Exception:
            if page:
                try:
                    page.close()
                except Exception:
                    pass
            self._close_page()
            error = MuseProxyError if proxy else MuseGenerationError
            raise error("无法创建该账号的独立浏览器会话；未回退共享标签页或直连") from None

    @staticmethod
    def _harvest_response_cookies(resp, cur_cookies: dict, cur_exp: dict,
                                  ignore_deletions: bool = False) -> bool:
        """按原始 Set-Cookie 顺序提取轮换 Cookie（兼容同响应先 Max-Age=0 清旧域再下发新值，及测试桩 CookieJar）。"""
        from email.utils import parsedate_to_datetime
        from http.cookies import SimpleCookie
        from store import EPHEMERAL_AUTH_COOKIES

        rotated = False
        raw_list: list[str] = []
        raw_obj = getattr(resp, "raw", None)
        raw_headers = getattr(raw_obj, "headers", None)
        if raw_headers is not None:
            if hasattr(raw_headers, "getlist"):
                raw_list = list(raw_headers.getlist("Set-Cookie") or [])
            elif hasattr(raw_headers, "get_all"):
                raw_list = list(raw_headers.get_all("Set-Cookie") or [])

        if raw_list:
            now_ts = int(time.time())
            for header in raw_list:
                sc = SimpleCookie()
                try:
                    sc.load(header)
                except Exception:
                    continue
                for name, morsel in sc.items():
                    val = morsel.value
                    max_age = str(morsel["max-age"] or "").strip()
                    expires_raw = str(morsel["expires"] or "").strip()
                    is_delete = (
                        val == ""
                        or max_age == "0"
                        or (max_age.lstrip("-").isdigit() and int(max_age) <= 0)
                    )
                    if is_delete:
                        if not ignore_deletions:
                            cur_cookies.pop(name, None)
                            cur_exp.pop(name, None)
                        continue
                    if cur_cookies.get(name) != val and name not in EPHEMERAL_AUTH_COOKIES:
                        rotated = True
                    cur_cookies[name] = val
                    exp_ts = None
                    if max_age.isdigit():
                        exp_ts = now_ts + int(max_age)
                    elif expires_raw:
                        try:
                            exp_ts = int(parsedate_to_datetime(expires_raw).timestamp())
                        except Exception:
                            exp_ts = None
                    if exp_ts and exp_ts > 0:
                        cur_exp[name] = exp_ts
            return rotated

        for c in (getattr(resp, "cookies", None) or []):
            if getattr(c, "value", None):
                if cur_cookies.get(c.name) != c.value and c.name not in EPHEMERAL_AUTH_COOKIES:
                    rotated = True
                cur_cookies[c.name] = c.value
            if getattr(c, "expires", None):
                cur_exp[c.name] = int(float(c.expires))
        return rotated

    @staticmethod
    def needs_one_tap_renewal(cookies: dict | None,
                              expires: dict | None = None,
                              now: float | None = None) -> bool:
        from store import needs_one_tap_renewal as _needs
        return _needs(cookies, expires, now)

    @staticmethod
    def _renew_one_tap_with_proxy(cookies: dict, expires: dict | None,
                                  proxy: dict | None, proxy_options: dict) -> dict:
        """通过 muse.ai 原生 One-Tap 协议静默续签 hatch_sess (+30d) / __Host-hatch_one_tap (+90d) / device (+30d)。"""
        import requests
        from store import EPHEMERAL_AUTH_COOKIES, ONE_TAP_COOKIE, clean_auth_cookies

        base_cookies, base_exp = clean_auth_cookies(cookies, expires)
        if not base_cookies.get(ONE_TAP_COOKIE):
            raise MuseAuthError("账号缺少 __Host-hatch_one_tap 免密凭据，无法自动免密续签")

        # 构造未登录态握手 Cookie 罐（剥离旧 hatch_sess / hatch_vml，保留 __Host-hatch_one_tap / device / datr）
        flow_jar = {k: v for k, v in base_cookies.items() if k not in ("hatch_sess", "hatch_vml")}
        flow_exp = {k: v for k, v in base_exp.items() if k in flow_jar}

        base_headers = {
            "User-Agent": "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/135.0.0.0 Safari/537.36",
            "Accept": "*/*",
            "Content-Type": "application/json",
            "Origin": "https://muse.ai",
            "Referer": "https://muse.ai/login",
            "Sec-Fetch-Site": "same-origin",
            "Sec-Fetch-Mode": "cors",
            "Sec-Fetch-Dest": "empty",
        }

        def _post_native(endpoint: str, payload: dict, csrf_token: str | None = None, timeout: int = 15):
            hdrs = dict(base_headers)
            if csrf_token:
                hdrs["X-Hatch-CSRF-Token"] = csrf_token
            hdrs["Cookie"] = "; ".join(f"{k}={v}" for k, v in flow_jar.items() if v)
            try:
                resp = requests.post(
                    f"https://muse.ai/api/auth/native/{endpoint}",
                    headers=hdrs,
                    data=json.dumps(payload),
                    timeout=timeout,
                    allow_redirects=False,
                    **proxy_options,
                )
            except requests.RequestException as exc:
                if proxy:
                    raise MuseProxyError(
                        f"账号代理请求 One-Tap /{endpoint} 失败 ({type(exc).__name__})；未回退直连") from None
                raise MuseGenerationError(
                    f"One-Tap /{endpoint} 网络请求失败 ({type(exc).__name__})") from None
            if proxy and resp.status_code == 407:
                raise MuseProxyError("账号代理认证失败 (HTTP 407)，One-Tap 免密续签中止")
            MuseEngine._harvest_response_cookies(resp, flow_jar, flow_exp)
            return resp

        r_restart = _post_native("restart", {})
        if r_restart.status_code not in (200, 201):
            raise MuseGenerationError(f"One-Tap /restart 返回 HTTP {r_restart.status_code}")
        try:
            j_restart = r_restart.json()
        except ValueError:
            raise MuseGenerationError("One-Tap /restart 返回非 JSON") from None
        csrf = j_restart.get("csrf_token") if isinstance(j_restart, dict) else None
        if not isinstance(csrf, str) or not csrf:
            raise MuseGenerationError("One-Tap /restart 未返回有效 csrf_token")

        saved_accounts = j_restart.get("saved_accounts") if isinstance(j_restart, dict) else None
        if not isinstance(saved_accounts, list) or not saved_accounts:
            r_saved = _post_native("saved-accounts", {}, csrf_token=csrf)
            if r_saved.status_code != 200:
                raise MuseGenerationError(f"One-Tap /saved-accounts 返回 HTTP {r_saved.status_code}")
            try:
                j_saved = r_saved.json()
            except ValueError:
                raise MuseGenerationError("One-Tap /saved-accounts 返回非 JSON") from None
            saved_accounts = j_saved.get("saved_accounts") if isinstance(j_saved, dict) else None

        candidate = next(
            (item for item in (saved_accounts or [])
             if isinstance(item, dict)
             and isinstance(item.get("saved_account_id"), str)
             and item["saved_account_id"]
             and item.get("one_tap_available", True) is not False),
            None,
        )
        if not candidate:
            raise MuseAuthError("One-Tap 免密卡片不可用或已失效，请在官网重新登录一次")

        r_login = _post_native(
            "one-tap-login",
            {"saved_account_id": candidate["saved_account_id"], "security_key_related_origins": False},
            csrf_token=csrf,
            timeout=20,
        )
        if r_login.status_code not in (200, 201, 302, 303):
            raise MuseAuthError(f"One-Tap 免密续签被拒 (HTTP {r_login.status_code})")
        if r_login.status_code in (200, 201):
            try:
                j_login = r_login.json()
            except ValueError:
                j_login = {}
            if isinstance(j_login, dict):
                if j_login.get("one_tap") == "unavailable":
                    raise MuseAuthError(f"One-Tap 免密续签不可用 ({j_login.get('reason') or 'unavailable'})")
                if j_login.get("registration_state") == "two_factor_required":
                    raise MuseAuthError("One-Tap 免密续签需二次验证 (2FA)")
                if j_login.get("reactivation_required") is True:
                    raise MuseAuthError("账号需在官网确认重新激活 (reactivation_required)")

        if not flow_jar.get("hatch_sess"):
            raise MuseAuthError("One-Tap 免密续签未下发新 hatch_sess")

        merged_cookies = {
            **{k: v for k, v in base_cookies.items() if k not in EPHEMERAL_AUTH_COOKIES},
            **{k: v for k, v in flow_jar.items() if v and k not in EPHEMERAL_AUTH_COOKIES},
        }
        merged_exp = {
            **{k: v for k, v in base_exp.items() if k not in EPHEMERAL_AUTH_COOKIES},
            **{k: v for k, v in flow_exp.items() if k not in EPHEMERAL_AUTH_COOKIES},
        }
        merged_cookies, merged_exp = clean_auth_cookies(merged_cookies, merged_exp)
        return {
            "ok": True,
            "one_tap_renewed": True,
            "cookies": merged_cookies,
            "cookies_exp": merged_exp,
            "display_label": candidate.get("display_label"),
        }

    @staticmethod
    def renew_one_tap_http(cookies: dict, expires: dict | None = None,
                           proxy: dict | None = None) -> dict:
        """独立调用 One-Tap 静默免密续签（严格遵循账号独立代理上下文）。"""
        with request_proxy_context(proxy) as proxy_options:
            return MuseEngine._renew_one_tap_with_proxy(cookies, expires, proxy, proxy_options)

    @staticmethod
    def renew_session_http(cookies: dict, expires: dict | None = None,
                           wake_vm: bool = True, proxy: dict | None = None,
                           allow_one_tap: bool = True) -> dict:
        """双层静默保活续签：
        1. 当 hatch_sess(<15d) / device(<15d) / one_tap(<30d) 进入续签窗口，或 /api/session 返回 401 时，
           自动调用原生 One-Tap 免密协议续签 hatch_sess (+30d) 与 __Host-hatch_one_tap (+90d)；
        2. 调用 muse.ai/api/session 续签 hatch_vml (+48h)，并按需调用 /api/hatch/vm/wake 唤醒工作区 VM。"""
        import requests
        from store import EPHEMERAL_AUTH_COOKIES, ONE_TAP_COOKIE, clean_auth_cookies

        with request_proxy_context(proxy) as proxy_options:
            cur_cookies, cur_exp = clean_auth_cookies(cookies, expires)
            one_tap_renewed = False
            one_tap_pruned = False
            one_tap_attempted = False

            if allow_one_tap and MuseEngine.needs_one_tap_renewal(cur_cookies, cur_exp):
                one_tap_attempted = True
                try:
                    ot_res = MuseEngine._renew_one_tap_with_proxy(
                        cur_cookies, cur_exp, proxy, proxy_options)
                    cur_cookies = ot_res["cookies"]
                    cur_exp = ot_res["cookies_exp"]
                    one_tap_renewed = True
                    log.info("【One-Tap 免密续签】已自动续签 30 天 hatch_sess 与 90 天 one_tap (%s)",
                             ot_res.get("display_label") or "ok")
                except MuseProxyError:
                    raise
                except MuseAuthError as ot_auth_exc:
                    # 免密凭据本身已被上游判定失效（如 invalidNonce / 2FA / 无可用卡片），剔除死令牌避免每 15 分钟重复空刷
                    cur_cookies.pop(ONE_TAP_COOKIE, None)
                    cur_exp.pop(ONE_TAP_COOKIE, None)
                    one_tap_pruned = True
                    if not cur_cookies.get("hatch_sess"):
                        raise
                    log.warning("【One-Tap 预续签】免密令牌已失效并自动剔除，继续使用现有 hatch_sess: %s", ot_auth_exc)
                except Exception as ot_exc:
                    if not cur_cookies.get("hatch_sess"):
                        raise
                    log.warning("【One-Tap 预续签】免密刷新未成功，继续使用现有 hatch_sess 检测: %s", ot_exc)

            def _fetch_session():
                hdrs = {
                    "User-Agent": "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/135.0.0.0 Safari/537.36",
                    "Origin": "https://muse.ai",
                    "Referer": "https://muse.ai/thread/new",
                    "Sec-Fetch-Site": "same-origin",
                    "Sec-Fetch-Mode": "cors",
                    "Sec-Fetch-Dest": "empty",
                    "Cookie": "; ".join(f"{k}={v}" for k, v in cur_cookies.items()
                                        if v and k not in EPHEMERAL_AUTH_COOKIES),
                }
                try:
                    return hdrs, requests.get("https://muse.ai/api/session", headers=hdrs,
                                              timeout=12, allow_redirects=False, **proxy_options)
                except requests.RequestException as exc:
                    # 不回显请求内容：异常可能包含带凭据的代理 URL。
                    if proxy:
                        raise MuseProxyError(
                            f"账号代理请求失败 ({type(exc).__name__})；请检查代理连接或认证，未回退直连") from None
                    raise MuseGenerationError(
                        f"/api/session 网络请求失败 ({type(exc).__name__})；请检查服务器网络/代理后重试") from None

            headers, r = _fetch_session()
            if proxy and r.status_code == 407:
                raise MuseProxyError("账号代理认证失败 (HTTP 407)，请检查代理用户名和密码")

            # 被动自愈：hatch_sess 已满 30 天过期返回 401 时，若持有 __Host-hatch_one_tap 立即静默免密重登一次
            if r.status_code == 401 and allow_one_tap and not one_tap_attempted and cur_cookies.get(ONE_TAP_COOKIE):
                one_tap_attempted = True
                try:
                    ot_res = MuseEngine._renew_one_tap_with_proxy(
                        cur_cookies, cur_exp, proxy, proxy_options)
                    cur_cookies = ot_res["cookies"]
                    cur_exp = ot_res["cookies_exp"]
                    one_tap_renewed = True
                    log.info("【One-Tap 401 自愈】账号 hatch_sess 已过期，免密自动重登成功 (%s)",
                             ot_res.get("display_label") or "ok")
                    headers, r = _fetch_session()
                    if proxy and r.status_code == 407:
                        raise MuseProxyError("账号代理认证失败 (HTTP 407)，请检查代理用户名和密码")
                except MuseProxyError:
                    raise
                except Exception as ot_exc:
                    log.warning("【One-Tap 401 自愈】免密重登未通过: %s", ot_exc)

            if r.status_code == 401:
                raise MuseAuthError("会话认证失败 (/api/session HTTP 401)，请在官网确认登录后重新导入 cookie")
            if r.status_code != 200:
                hint = ("访问被拒绝，请检查服务器出口/地区/访问限制；不能据此判定 Cookie 失效"
                        if r.status_code == 403 else "上游请求未成功，请稍后重试并检查服务器网络")
                raise MuseGenerationError(f"/api/session HTTP {r.status_code}：{hint}")
            try:
                sj = r.json()
            except ValueError:
                raise MuseGenerationError("/api/session HTTP 200 返回非 JSON；会话状态未确认") from None
            if not isinstance(sj, dict):
                raise MuseGenerationError("/api/session HTTP 200 未返回 assigned 会话；请在官网检查账号/工作区状态")
            # A genuine session answer may rotate credentials even when no workspace is
            # assigned. Harvest Set-Cookie before evaluating the workspace status.
            rotated = MuseEngine._harvest_response_cookies(
                r, cur_cookies, cur_exp, ignore_deletions=True) or one_tap_renewed or one_tap_pruned
            cur_cookies, cur_exp = clean_auth_cookies(cur_cookies, cur_exp)
            if sj.get("status") != "assigned":
                status = sj.get("status")
                raise MuseSessionUnavailable(
                    f"/api/session HTTP 200 未返回 assigned 会话（status={status}）；"
                    f"工作区暂未分配，已保留 muse.ai 轮换下发的新 cookie",
                    cur_cookies, cur_exp, rotated)
            vm_id = sj.get("vm_id")
            vm_state = sj.get("vm_state")
            wake_ok = False
            wake_requested = False
            if wake_vm and vm_id and vm_state != "DISABLED":
                try:
                    headers["Cookie"] = "; ".join(f"{k}={v}" for k, v in cur_cookies.items() if v)
                    rw = requests.post("https://muse.ai/api/hatch/vm/wake", headers=headers, json={
                        "vm_id": vm_id,
                        "retry_count": 0,
                        "connect_attempt_id": str(uuid.uuid4()),
                    }, timeout=8, allow_redirects=False, **proxy_options)
                    if proxy and rw.status_code == 407:
                        raise MuseProxyError("账号代理认证失败 (HTTP 407)，未完成 VM 唤醒")
                    wake_requested = rw.status_code == 200
                    MuseEngine._harvest_response_cookies(
                        rw, cur_cookies, cur_exp, ignore_deletions=True)
                    headers["Cookie"] = "; ".join(f"{k}={v}" for k, v in cur_cookies.items() if v)
                    if wake_requested:
                        # HTTP 200 acknowledges the request; only session state confirms the VM woke.
                        verify = requests.get("https://muse.ai/api/session", headers=headers,
                                              timeout=12, allow_redirects=False, **proxy_options)
                        if proxy and verify.status_code == 407:
                            raise MuseProxyError("账号代理认证失败 (HTTP 407)，未完成 VM 状态确认")
                        MuseEngine._harvest_response_cookies(
                            verify, cur_cookies, cur_exp, ignore_deletions=True)
                        if verify.status_code == 200:
                            verified_session = verify.json()
                            if isinstance(verified_session, dict) and verified_session.get("status") == "assigned":
                                vm_state = verified_session.get("vm_state") or vm_state
                                wake_ok = vm_state == "RUNNING"
                except MuseProxyError:
                    raise
                except requests.RequestException as exc:
                    if proxy:
                        raise MuseProxyError(
                            f"经账号代理唤醒或确认 VM 失败 ({type(exc).__name__})；未回退直连") from None
                except Exception:
                    pass
            cur_cookies, cur_exp = clean_auth_cookies(cur_cookies, cur_exp)
            return {
                "ok": sj.get("status") == "assigned",
                "status": sj.get("status"),
                "vm_id": vm_id,
                "vm_state": vm_state,
                "wake_ok": wake_ok,
                "wake_requested": wake_requested,
                "one_tap_renewed": one_tap_renewed,
                "cookies": cur_cookies,
                "cookies_exp": cur_exp,
            }

    def _apply_cookies(self, page: CDP, cookies: dict, expires: dict | None = None):
        """注入 cookie。彻底清空旧账号 cookie 保证隔离；__Host- 前缀按 RFC 注入无 domain 主机级凭据；未知 expires 不伪造 7 天有效期。"""
        from store import EPHEMERAL_AUTH_COOKIES
        try:
            page.send("Network.clearBrowserCookies")
        except Exception:
            pass
        now = time.time()
        for name, value in cookies.items():
            if not value or name in EPHEMERAL_AUTH_COOKIES:
                continue
            exp = (expires or {}).get(name)
            exp_val = None
            if exp:
                try:
                    raw_exp = float(exp)
                    if raw_exp > 0:
                        exp_val = raw_exp if raw_exp > now + 300 else (now + 300)
                except (TypeError, ValueError):
                    exp_val = None
            if name.startswith("__Host-"):
                params = {
                    "name": name,
                    "value": value,
                    "url": "https://muse.ai/",
                    "path": "/",
                    "secure": True,
                    "httpOnly": True,
                    "sameSite": "Strict",
                }
                if exp_val is not None:
                    params["expires"] = exp_val
                try:
                    page.send("Network.setCookie", params)
                except Exception:  # noqa: BLE001
                    pass
                continue
            for dom in (".muse.ai", "muse.ai"):
                params = {
                    "name": name,
                    "value": value,
                    "domain": dom,
                    "path": "/",
                    "secure": True,
                }
                if exp_val is not None:
                    params["expires"] = exp_val
                try:
                    page.send("Network.setCookie", params)
                except Exception:  # noqa: BLE001
                    pass

    def read_cookies(self) -> dict[str, dict]:
        """从当前页面读回 cookie（**包含 httpOnly**，这是网页 JS 做不到的）。

        返回 {name: {"value":..., "expires": unix秒 或 -1}}。
        用途：muse.ai 在访问时会续期部分 cookie，生成完读回来写进账号池，
        账号就不容易过期。
        """
        if not self.page:
            return {}
        try:
            msg = self.page.send("Network.getCookies",
                                 {"urls": [self.cfg.site_url]}, timeout=20)
        except Exception:  # noqa: BLE001
            return {}
        out: dict[str, dict] = {}
        for c in (msg.get("result", {}).get("cookies") or []):
            name = c.get("name")
            if not name:
                continue
            try:
                exp = int(float(c.get("expires", -1)))
            except (TypeError, ValueError):
                exp = -1
            out[name] = {"value": c.get("value", ""), "expires": exp}
        return out

    def _wait_ws_ready(self, page: CDP, timeout: float = 15.0) -> bool:
        """等待 muse.ai 页面完成 React hydration 且不再处于 Connecting... 状态。"""
        deadline = time.time() + timeout
        while time.time() < deadline:
            try:
                st = page.js("""(function(){
                    if (document.readyState !== 'complete') return 'loading';
                    if (!document.querySelector('textarea')) return 'no-ta';
                    var h = document.querySelector('[data-hatch-shell-hydration-state]');
                    if (h && h.getAttribute('data-hatch-shell-hydration-state') !== 'hydrated') return 'hydrating';
                    var b = document.body ? (document.body.innerText || '') : '';
                    if (b.indexOf('Connecting...') !== -1) return 'connecting';
                    // Empty composers may not render Send until text has been entered.
                    if (document.querySelector('textarea').disabled) return 'input-disabled';
                    return 'ready';
                })()""")
                if st == "ready":
                    return True
            except Exception:
                pass
            time.sleep(0.1)
        return False

    def reset_thread(self, for_chat: bool = False, thread_id: str | None = None):
        """关闭残留弹窗并确保处于干净会话（或指定 thread_id 会话）且 WebSocket 已就绪。
        对于纯文本对话（for_chat=True），若当前热页面无附件、无卡死且气泡数较少，直接复用现有热连接以实现 2s 级秒回。"""
        if not self.page:
            return
        target_tid = (thread_id or "").strip()
        if target_tid and target_tid != "new":
            target_path = f"/thread/{target_tid}"
            try:
                cur_path = str(self.page.js("window.location.pathname || ''") or "")
                has_stuck = bool(self.page.js("""(function(){
                    var d = document.querySelector('[role="dialog"]');
                    if (d) {
                        var c = d.querySelector('button[aria-label*="close" i], button[aria-label*="关闭"], [data-testid*="close" i]');
                        if (c) c.click();
                    }
                    var hasStop = !!(document.querySelector('[data-testid="hatch-composer-stop-button"]')
                        || document.querySelector('button[aria-label*="Stop" i]')
                        || document.querySelector('button[aria-label*="停止"]'));
                    var bodyTxt = document.body ? (document.body.innerText || '') : '';
                    return hasStop || bodyTxt.indexOf('Still sending') !== -1 || bodyTxt.indexOf('Connecting...') !== -1;
                })()"""))
                if cur_path != target_path or has_stuck:
                    self.page.send("Page.navigate", {"url": f"https://muse.ai{target_path}"})
                    t_end = time.time() + 12.0
                    found_textarea = False
                    while time.time() < t_end:
                        time.sleep(0.1)
                        ready = self.page.js("""(function(){
                            return document.readyState === 'complete' && !!document.querySelector('textarea');
                        })()""")
                        if ready:
                            found_textarea = True
                            break
                    if not found_textarea:
                        # Fallback to a fresh thread if the requested thread_id failed to load
                        self.page.send("Page.navigate", {"url": "https://muse.ai/thread/new"})
                        t_end2 = time.time() + 10.0
                        while time.time() < t_end2:
                            time.sleep(0.08)
                            if self.page.js("document.readyState === 'complete' && !!document.querySelector('textarea')"):
                                break
                    else:
                        # Wait briefly for existing thread history bubbles to hydrate so base_agent/base_img_srcs are accurate
                        t_hist = time.time() + 4.0
                        last_len = -1
                        stable_hist = 0
                        while time.time() < t_hist:
                            time.sleep(0.15)
                            try:
                                cur_len = int(self.page.js("document.querySelectorAll('div[class*=\"hatch-chat-groupable-bubble\"]').length") or 0)
                            except Exception:
                                cur_len = 0
                            if cur_len > 0 and cur_len == last_len:
                                stable_hist += 1
                                if stable_hist >= 3:
                                    break
                            else:
                                last_len = cur_len
                                stable_hist = 0
                self._wait_ws_ready(self.page, timeout=12.0)
                return
            except Exception:
                pass
        try:
            needs_nav = self.page.js("""(function(forChat){
                var d = document.querySelector('[role="dialog"]');
                if (d) {
                    // 优先点明确的关闭按钮；视频查看器里第一个按钮可能是「下载」，不能盲点
                    var c = d.querySelector('button[aria-label*="close" i], button[aria-label*="关闭"], [data-testid*="close" i]');
                    if (c) c.click();
                    else if (d.querySelector('video')) {
                        var t = document.activeElement || document.body;
                        t.dispatchEvent(new KeyboardEvent('keydown', {key:'Escape', code:'Escape', keyCode:27, which:27, bubbles:true, cancelable:true}));
                    } else {
                        var b = d.querySelector('button');
                        if (b) b.click();
                    }
                }
                var scope = document.querySelector('main,[class*="chat-scroll"],[class*="hatch-chat-scroll"]') || document.body;
                var bubbleCount = scope ? scope.querySelectorAll('div[class*="hatch-chat-groupable-bubble"]').length : 0;
                var hasAtts = document.querySelectorAll('[data-testid^="hatch-chat-attachment-presentation-"]').length > 0;
                var hasStop = !!(document.querySelector('[data-testid="hatch-composer-stop-button"]')
                    || document.querySelector('button[aria-label*="Stop" i]')
                    || document.querySelector('button[aria-label*="停止"]'));
                var bodyTxt = document.body ? (document.body.innerText || '') : '';
                var hasStuck = bodyTxt.indexOf('Still sending') !== -1 || bodyTxt.indexOf('Connecting...') !== -1;
                if (hasStop || hasStuck || hasAtts) return true;
                if (forChat) {
                    return bubbleCount >= 24;
                }
                return (window.location.pathname !== '/thread/new') || bubbleCount > 0;
            })(%s)""" % ("true" if for_chat else "false"))
            if needs_nav:
                self.page.send("Page.navigate", {"url": "https://muse.ai/thread/new"})
                t_end = time.time() + 10.0
                while time.time() < t_end:
                    time.sleep(0.08)
                    ready = self.page.js("""(function(){
                        return document.readyState === 'complete'
                            && !!document.querySelector('textarea')
                            && document.querySelectorAll('div[class*="hatch-chat-groupable-bubble"]').length === 0;
                    })()""")
                    if ready:
                        break
                self._wait_ws_ready(self.page, timeout=12.0)
        except Exception:
            pass

    # Set by the app: persist cookies that muse.ai rotated during an engine-side renewal.
    cookie_sink = None

    def _report_rotated_cookies(self, account_id, cookies: dict, expires: dict | None):
        sink = self.cookie_sink
        if not (sink and account_id and cookies):
            return
        try:
            sink(account_id, dict(cookies), dict(expires or {}))
        except Exception as e:  # noqa: BLE001
            log.warning("保存轮换后的 cookie 失败 %s: %s", account_id, e)

    def ensure_page(self, cookies: dict, expires: dict | None = None, account_id: str | None = None):
        resolver = getattr(self, "proxy_resolver", None)
        local = self._ensure_local()
        # A lease snapshots routing; a concurrent config edit must never change its exit.
        proxy = copy.deepcopy(local.proxy_snapshot if hasattr(local, "proxy_snapshot")
                              else resolver(account_id) if resolver and account_id else None)
        if (self.page is not None
                and getattr(self._ensure_local(), "proxy_config", None) == proxy
                and (account_id is None or getattr(self, "current_acc_id", None) == account_id)):
            try:
                if self.page.js("!!document.querySelector('textarea')") and self._wait_ws_ready(self.page, timeout=8.0):
                    return self.page
            except Exception:
                pass
        self._close_page()
        # 仅当距离上次 HTTP 续签超过 10 分钟时才在主链路调用 /api/session，避免每次切号重复阻塞
        last_map = getattr(self, "_last_http_renew", None)
        if last_map is None:
            last_map = {}
            self._last_http_renew = last_map
        now_ts = time.time()
        if not account_id or (now_ts - last_map.get(account_id, 0) > 600):
            try:
                renewed = self.renew_session_http(cookies, expires, wake_vm=True,
                                                  **({"proxy": proxy} if proxy else {}))
                if renewed.get("cookies"):
                    cookies = renewed["cookies"]
                if renewed.get("cookies_exp"):
                    expires = renewed["cookies_exp"]
                if account_id:
                    last_map[account_id] = now_ts
            except (MuseAuthError, MuseProxyError):
                raise
            except MuseSessionUnavailable as e:
                if e.cookies:
                    cookies = e.cookies
                    expires = e.cookies_exp or expires
                    if e.rotated:
                        self._report_rotated_cookies(account_id, cookies, expires)
                if account_id:
                    last_map[account_id] = now_ts
                log.warning("预续签 /api/session 未分配工作区（继续用%s cookie 加载页面）: %s",
                            "轮换后的新" if e.rotated else "现有", e)
            except Exception as e:
                log.warning("预续签 /api/session 失败（继续尝试浏览器加载）: %s", e)

        page = self._open_page(proxy=proxy) if proxy else self._open_page()
        self.page = page  # Cleanup must also own pages that never become ready.
        self._ensure_local().proxy_config = proxy
        self._apply_cookies(page, cookies, expires)
        page.send("Page.navigate", {"url": "https://muse.ai/thread/new"})
        _raw_lw = getattr(self.cfg, "login_wait", None)
        login_wait = 60.0 if _raw_lw is None else float(_raw_lw)
        if login_wait > 20.0:
            first_wait = min(45.0, login_wait * 0.5)
            if self._wait_ws_ready(page, timeout=first_wait):
                self.current_acc_id = account_id
                return page
            try:
                early_body = (page.js("document.body ? document.body.innerText.slice(0,1200) : ''") or "").lower()
            except Exception:
                early_body = ""
            fast_fail = (
                (proxy and re.search(r"err_(?:proxy|tunnel)|proxy authentication|代理认证失败", early_body, re.I))
                or re.search(r"log in|sign in|create an account|登录|use another account", early_body)
            )
            if not fast_fail:
                rest_wait = max(15.0, login_wait - first_wait)
                log.warning("muse.ai 首轮导航 %.0fs 未就绪，正在重发 Page.navigate（剩余预算 %.0fs）...",
                            first_wait, rest_wait)
                try:
                    page.send("Page.navigate", {"url": "https://muse.ai/thread/new"})
                except Exception:
                    pass
                if self._wait_ws_ready(page, timeout=rest_wait):
                    self.current_acc_id = account_id
                    return page
        elif self._wait_ws_ready(page, timeout=login_wait):
            self.current_acc_id = account_id
            return page
        try:
            body = (page.js("document.body ? document.body.innerText.slice(0,1200) : ''") or "").lower()
        except Exception:
            body = ""
        self._close_page()
        if proxy and re.search(r"err_(?:proxy|tunnel)|proxy authentication|代理认证失败", body, re.I):
            raise MuseProxyError("账号代理浏览器连接失败，请检查节点或认证；未回退直连")
        if "connecting..." in body:
            raise MuseGenerationError("页面网关连接超时 (Connecting...)，正在自动切换账号")
        # Distinguish an expired session from a page that never became ready.
        if re.search(r"log in|sign in|create an account|登录|use another account", body):
            raise MuseAuthError("会话已被 muse.ai 登出（可能被其它登录挤掉或触发风控），"
                                "请用浏览器扩展重新导入 cookie")
        raise MuseGenerationError("muse.ai 页面加载超时（未出现聊天输入框），请检查服务器网络后重试；未确认会话失效")

    def close_current_page(self):
        """显式释放当前线程所持有的页面和隔离上下文。"""
        self._close_page()

    def refresh(self, cookies: dict, expires: dict | None = None, account_id: str | None = None):
        self._close_page()
        return self.ensure_page(cookies, expires, account_id=account_id)

    # ---------------- 额度查询（Settings 面板） ----------------
    # muse.ai 的额度在底部 Settings 菜单 → Settings 项 → 设置面板的
    # General → Usage 区块里，形如：
    #   Free plan
    #   Weekly limit resets on Sep 30
    #   1% used
    #   Additional tokens / Never expires / 0% used (2B tokens left)
    def _click_point(self, x: int, y: int):
        for t in ("mousePressed", "mouseReleased"):
            self.page.send("Input.dispatchMouseEvent",
                           {"type": t, "x": x, "y": y,
                            "button": "left", "clickCount": 1})

    _CLICK_JS = (
        "(function(){var sel=%s;"
        "var b=[...document.querySelectorAll(sel)]"
        ".filter(function(x){return x.offsetParent!==null;})[0];"
        "if(!b)return null;var r=b.getBoundingClientRect();"
        "return JSON.stringify({x:Math.round(r.x+r.width/2),"
        "y:Math.round(r.y+r.height/2)});})()")

    _QUOTA_SETTINGS_JS = r"""(() => {
        const visible = e => e.getClientRects().length > 0
            && getComputedStyle(e).visibility !== 'hidden';
        const labels = ['Settings', '設定', '设置'];
        const b = [...document.querySelectorAll('[data-testid="hatch-dock-more"]')].find(visible)
            || [...document.querySelectorAll('button,[role=button]')].find(e =>
                visible(e) && labels.includes((e.getAttribute('aria-label') || '').trim()));
        if (!b) return null;
        const r = b.getBoundingClientRect();
        return JSON.stringify({x:Math.round(r.x+r.width/2),y:Math.round(r.y+r.height/2)});
    })()"""

    _QUOTA_MENU_JS = r"""(() => {
        const visible = e => e.getClientRects().length > 0
            && getComputedStyle(e).visibility !== 'hidden';
        const labels = ['Settings', '設定', '设置'];
        const exact = e => labels.includes((e.textContent || '').trim());
        // Menu items include a shortcut suffix (for example 設定Ctrl+,).
        const b = [...document.querySelectorAll('[role=menuitem]')].find(e =>
            visible(e) && (exact(e) || [...e.querySelectorAll('span,div')].some(exact)))
            || [...document.querySelectorAll('[role=menu] button,[role=menu] span,[role=menu] div')]
                .find(e => visible(e) && exact(e));
        if (!b) return null;
        const r = b.getBoundingClientRect();
        return JSON.stringify({x:Math.round(r.x+r.width/2),y:Math.round(r.y+r.height/2)});
    })()"""

    _QUOTA_DIALOG_JS = r"""(() => {
        const d = [...document.querySelectorAll('[role=dialog],[aria-modal=true]')]
            .find(e => e.getClientRects().length > 0 && getComputedStyle(e).visibility !== 'hidden');
        return d ? (d.innerText || '') : '';
    })()"""

    def _quota_click(self, expr: str, error: str, timeout: float = 8.0):
        deadline = time.monotonic() + timeout
        while True:
            raw = self.page.js(expr)
            if raw:
                pt = json.loads(raw)
                self._click_point(pt['x'], pt['y'])
                return
            if time.monotonic() >= deadline:
                raise MuseGenerationError(error)
            time.sleep(0.15)

    def _dismiss_quota_ui(self):
        # A failed lookup can leave a menu open; clean up menus and dialogs.
        for _ in range(2):
            for typ in ('keyDown', 'keyUp'):
                self.page.send('Input.dispatchKeyEvent',
                               {'type': typ, 'key': 'Escape', 'code': 'Escape',
                                'windowsVirtualKeyCode': 27, 'nativeVirtualKeyCode': 27})
            time.sleep(0.1)  # Let the UI finish closing before the next interaction.

    def quota(self, cookies: dict, expires: dict | None = None,
              account_id: str | None = None) -> dict:
        """Read one account's quota in a fresh, disposable browser context."""
        # Muse's Settings menu can remain in a half-closed React state after a read.
        # A disposable context is slower, but prevents consecutive reads from
        # inheriting stale UI and keeps account cookies strictly isolated.
        self._close_page()
        try:
            self.ensure_page(cookies, expires, account_id=account_id)
            self._quota_click(self._QUOTA_SETTINGS_JS, '找不到设置入口（Settings／設定／设置）')
            self._quota_click(self._QUOTA_MENU_JS, '设置菜单未出现可识别的设置项')
            deadline = time.monotonic() + 12.0
            while True:
                parsed = self._parse_quota(self.page.js(self._QUOTA_DIALOG_JS) or '')
                if parsed['found']:
                    return parsed
                if time.monotonic() >= deadline:
                    raise MuseGenerationError('额度面板未读到有效用量；旧缓存未覆盖')
                time.sleep(0.2)
        finally:
            self._close_page()

    @staticmethod
    def _parse_quota(txt: str) -> dict:
        """Parse English, traditional Chinese and simplified Chinese usage text."""
        normalized = unicodedata.normalize('NFKC', txt or '')
        lines = [ln.strip() for ln in normalized.splitlines() if ln.strip()]
        # Avoid unrelated account/profile text before the Usage section.
        start = next((i + 1 for i, ln in enumerate(lines)
                      if ln.lower() in ('usage', '用量', '使用量')), 0)
        lines = lines[start:]
        end = next((i for i, ln in enumerate(lines)
                    if ln.lower() in ('language', '语言', '語言')), len(lines))
        lines = lines[:end]
        out: dict = {'raw': '\n'.join(lines[:40])}
        for ln in lines:
            if re.fullmatch(r'.{1,60}?(?:\s+plan|計劃|计划|方案)', ln, re.I):
                out['plan'] = ln
                break
        text = '\n'.join(lines)
        reset = re.search(r'Weekly limit resets? on ([^\n]+)', text, re.I)
        if not reset:
            reset = re.search(
                r'(?:每(?:週|周|星期)|週|周)(?:上限|限額|限额|額度|额度)'
                r'(?:會|会|將|将)?(?:於|于|在)\s*([^\n]+?)\s*(?:重設|重置)', text)
        if reset:
            out['weekly_reset'] = reset.group(1).strip()

        extra_at = next((i for i, ln in enumerate(lines) if re.match(
            r'^(?:(?:Additional|Extra)\s+tokens|(?:額外|额外)(?:的)?(?:符元|符記|代幣|代币|令牌|憑證|凭证|tokens))',
            ln, re.I)), len(lines))

        def percentage(line):
            m = re.search(r'(\d+(?:\.\d+)?)\s*%\s*(?:used\b|已(?:使)?用)', line, re.I)
            if not m:
                m = re.search(r'已(?:使)?用\s*(\d+(?:\.\d+)?)\s*%', line)
            if not m:
                return None
            value = float(m.group(1))
            if not 0 <= value <= 100:
                return None
            return int(value) if value.is_integer() else value

        for ln in lines[:extra_at]:
            value = percentage(ln)
            if value is not None:
                out['weekly_used_pct'] = value
                break
        for ln in lines[extra_at:]:
            value = percentage(ln)
            if value is not None:
                out['extra_used_pct'] = value
                left = re.search(r'\(([^)]+)\)', ln)
                if left:
                    out['extra_left'] = left.group(1).strip()
                break
        if re.search(r'Never expires|永不過期|永不过期', text, re.I):
            out['extra_expires'] = 'never'
        # A plan label alone is not a successful quota read. Preserve old cache.
        out['found'] = 'weekly_used_pct' in out
        return out

    # ---------------- 附件（生成结果） ----------------
    _ATT_JS = (
        "(function(){"
        "var list = []; var seen = new Set();"
        "function addEl(el, tid){"
        "  if(!el || seen.has(el)) return;"
        "  seen.add(el);"
        "  if(el.closest('form, [class*=chat-user-bubble], [class*=\"group/msg\"]')) return;"
        "  var v = el.querySelector('video') || (el.tagName === 'VIDEO' ? el : null);"
        "  var img = el.querySelector('img') || (el.tagName === 'IMG' ? el : null);"
        "  var isVid = (tid || '').includes('video') || !!v;"
        "  var primary = isVid ? (v || img) : (img || v);"
        "  var src = primary ? (primary.currentSrc || primary.src || '') : '';"
        "  var wrap = el.querySelector('[data-hatch-video-wrapper]');"
        "  if(src && !seen.has(src)){"
        "    seen.add(src);"
        "    list.push({"
        "      tid: tid || el.getAttribute('data-testid') || (isVid ? 'video' : 'image'),"
        "      hasVideo: !!v,"
        "      hasImg: !!img,"
        "      src: src,"
        "      vSrc: v ? (v.currentSrc || v.src || '') : '',"
        "      iSrc: img ? (img.currentSrc || img.src || '') : '',"
        "      w: primary ? (primary.videoWidth || primary.naturalWidth || 0) : 0,"
        "      h: primary ? (primary.videoHeight || primary.naturalHeight || 0) : 0,"
        "      videoWrapper: !!wrap,"
        "      videoReady: wrap ? (wrap.getAttribute('data-hatch-video-ready') || '') : '',"
        "      label: (wrap || el).getAttribute('aria-label') || ''"
        "    });"
        "  }"
        "}"
        "document.querySelectorAll('[data-testid^=\"hatch-chat-attachment-presentation-\"]').forEach(function(a){ addEl(a, a.getAttribute('data-testid')); });"
        "document.querySelectorAll('div[class*=\"hatch-agent-bubble-bg\"] img, div[class*=\"hatch-agent-bubble-bg\"] video').forEach(function(m){"
        "  var s = m.currentSrc || m.src || '';"
        "  if(s && !s.includes('avatar') && !s.includes('emoji')) addEl(m.parentElement || m, 'agent-media');"
        "});"
        "return JSON.stringify(list);"
        "})()"
    )

    def attachments(self) -> list[dict]:
        try:
            raw = self.page.js(self._ATT_JS)
            return json.loads(raw) if raw else []
        except Exception:  # noqa: BLE001
            return []

    # ---------------- 发送 ----------------
    # 检查「文字真的进了输入框 + Send 按钮真的被渲染出来」。
    # 两个条件缺一不可：Send 按钮只有 React state 里有文字才会渲染 ——
    # 它在，就说明 React 真的收到了输入（不是 DOM value 被改了而已）。
    _SEND_BUTTON_JS = r"""(function(){
        function visible(e){
            return e.getClientRects().length > 0
                && getComputedStyle(e).visibility !== 'hidden';
        }
        var ta = document.activeElement;
        if (!ta || !ta.matches('textarea') || !visible(ta)) {
            ta = Array.from(document.querySelectorAll('textarea')).find(visible);
        }
        if (!ta) return null;
        var label = /^(?:send(?:\s+message)?|发送(?:消息)?|發送(?:訊息)?|傳送(?:訊息)?|送出)$/i;
        var testId = /^(?:hatch-composer-send-button|composer-send-button|send-button)$/i;
        function isSend(b){
            // The Send button itself uses the bg-chat-user-bubble color class.
            // Exclude message containers, not buttons carrying that color token.
            if (!visible(b) || b.closest('aside,nav,[role="navigation"],'
                + 'div[class*="chat-user-bubble"],div[class*="group/msg"],'
                + 'div[class*="hatch-chat-groupable-bubble"]')) return false;
            return label.test((b.getAttribute('aria-label') || '').trim())
                || testId.test((b.getAttribute('data-testid') || '').trim())
                || label.test((b.innerText || '').trim());
        }
        // Search the nearest composer first. Never search the whole document:
        // a history preview may itself contain "send", "Resend" or "Send feedback".
        for (var r = ta.parentElement; r && r !== document.body; r = r.parentElement) {
            var b = Array.from(r.querySelectorAll('button,[role="button"]')).find(isSend);
            if (b) return b;
            if (r.matches('form,main,[role="main"]')) break;
        }
        return null;
    })()"""
    _SEND_DISABLED_JS = (
        "b.disabled || b.matches(':disabled')"
        " || b.getAttribute('aria-disabled') === 'true' || b.closest('[inert]')"
    )
    _SEND_STATE_JS = (
        "(function(){var ta=document.querySelector('textarea');"
        "var b=" + _SEND_BUTTON_JS + ";"
        "return JSON.stringify({v:ta?ta.value:'',btn:b?("
        + _SEND_DISABLED_JS + "?2:1):0});})()"
    )
    _CLICK_SEND_JS = (
        "(function(){var b=" + _SEND_BUTTON_JS + ";"
        "if(!b)return 'no-button';"
        "if(" + _SEND_DISABLED_JS + ")return 'disabled';"
        "b.click();return 'clicked';})()"
    )

    def _send(self, prompt: str):
        # 1. 确保 textarea 滚动到视口中央并获得真实焦点
        try:
            self.page.js("""(function(){
                var ta = document.querySelector('textarea');
                if (ta) {
                    ta.scrollIntoView({block: 'center', inline: 'nearest'});
                    ta.focus();
                }
            })()""")
        except Exception:
            pass
        time.sleep(0.1)

        rect = self.page.js(
            "(function(){var t=document.querySelector('textarea');if(!t)return null;"
            "var r=t.getBoundingClientRect();"
            "return JSON.stringify({x:Math.round(r.left+r.width/2),"
            "y:Math.round(r.top+r.height/2)});})()")
        if not rect:
            raise MuseGenerationError("找不到聊天输入框")
        c = json.loads(rect)
        for t in ("mousePressed", "mouseReleased"):
            self.page.send("Input.dispatchMouseEvent",
                           {"type": t, "x": c["x"], "y": c["y"],
                            "button": "left", "clickCount": 1})
        time.sleep(0.1)

        # 触发 React 18 原型 setter 以及 input/change 事件以同步发送按钮状态
        # （对于 DeepSeek/Codex 等 100KB+ 超长上下文，直接走原型 setter 仅需 <1s，避免 Input.insertText 逐字注入卡死）
        _SETTER_JS = (
            "(function(t){var ta=document.querySelector('textarea');"
            "if(!ta) return 0;"
            "ta.focus();"
            "var s=Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype,'value').set;"
            "s.call(ta,t);"
            "ta.dispatchEvent(new Event('input',{bubbles:true}));"
            "ta.dispatchEvent(new Event('change',{bubbles:true}));"
            "return (ta.value||'').length;})(%s)")
        val_len = self.page.js(_SETTER_JS % json.dumps(prompt)) or 0
        if not val_len and len(prompt) < 500:
            self.page.send("Input.insertText", {"text": prompt})
            self.page.js(_SETTER_JS % json.dumps(prompt))

        # 等待发送按钮就绪并点击
        clicked = "no-button"
        t_deadline = time.time() + 3.0
        while time.time() < t_deadline:
            res = self._click_send()
            if res == "clicked":
                clicked = "clicked"
                break
            time.sleep(0.08)

        if clicked != "clicked":
            # 兜底：Ctrl+Enter 或普通 Enter
            for combo in ({"modifiers": 1}, {}):
                for t in ("keyDown", "char", "keyUp"):
                    params = {"type": t, "key": "Enter", "code": "Enter",
                              "windowsVirtualKeyCode": 13, "nativeVirtualKeyCode": 13,
                              "modifiers": combo.get("modifiers", 0)}
                    if t == "char":
                        params["text"] = "\r"
                        params["unmodifiedText"] = "\r"
                    self.page.send("Input.dispatchKeyEvent", params)
                time.sleep(1.0)
                try:
                    if self.page.js("!(document.querySelector('textarea')||{value:''}).value"):
                        clicked = "enter-sent"
                        break
                except Exception:
                    pass
        time.sleep(0.3)
        return clicked

    def _composer_unsent(self) -> str:
        """输入框里还留着什么（没发出去的附件 / 文字）；空串 = 输入框是空的。读不到时按空处理（不误判）。"""
        try:
            n = int(self.page.js(self._ATTACHED_COUNT_JS) or 0)
            t = int(self.page.js("(document.querySelector('textarea')||{value:''}).value.length") or 0)
        except Exception:  # noqa: BLE001
            return ""
        parts = []
        if n:
            parts.append("%d 个附件" % n)
        if t:
            parts.append("%d 字提示词" % t)
        return "、".join(parts)

    def _click_send(self) -> str:
        """只点当前输入框的发送按钮（不重新填字），不把点击等同于上游送达。"""
        try:
            return str(self.page.js(self._CLICK_SEND_JS))
        except Exception:  # noqa: BLE001
            return "error"

    # ---------------- 等待生成 ----------------
    def _last_attachment(self) -> dict | None:
        atts = self.attachments()
        return atts[-1] if atts else None

    def _scroll_bottom(self):
        """滚到聊天底部。muse.ai 的聊天滚动容器是内层 div（不是 document），
        虚拟列表按滚动位置渲染节点 —— 不滚到底，新消息根本不在 DOM 里。"""
        try:
            self.page.js(
                "(function(){"
                "var els=[...document.querySelectorAll('*')].filter(function(e){"
                "var s=getComputedStyle(e);"
                "return (s.overflowY==='auto'||s.overflowY==='scroll')"
                "&&e.scrollHeight>e.clientHeight+100;});"
                "els.sort(function(a,b){return b.scrollHeight-a.scrollHeight;});"
                "if(els[0])els[0].scrollTop=els[0].scrollHeight;"
                "var s=document.scrollingElement||document.body;"
                "s.scrollTop=s.scrollHeight;"
                "var el=document.querySelector('textarea');"
                "if(el)el.scrollIntoView({block:'end'});return 1;})()")
        except Exception:  # noqa: BLE001
            pass

    def _wait_attachment(self, baseline_src: str, timeout: int, expect: str,
                         on_progress=None, base_agent_cnt: int = 0,
                         base_att_cnt: int = 0, stop_event=None, baseline_sources=None) -> dict | None:
        baseline_sources = set(baseline_sources or ()) | {baseline_src}
        deadline = time.time() + timeout
        t_start = time.time()
        stable_src, stable_n = "", 0
        last_txt, txt_stable = "", 0
        refusal_last, refusal_stable = "", 0
        seen_stop = False
        previous_state = None
        last_activity = t_start
        progress_sent = 0
        resent = False
        viewer_retry_at = 0.0
        option_clicks = 0
        option_txt, option_stable = "", 0
        option_retry_at = 0.0
        while time.time() < deadline:
            if stop_event is not None and stop_event.is_set():
                raise MuseGenerationError("客户端已断开连接，终止生成任务")
            time.sleep(0.6)
            self._scroll_bottom()
            atts = self.attachments()
            # 严格按期望类型挑选附件，绝不接受跨模态兜底（如将视频请求降级为图片封面）
            matching_atts = []
            for a in atts:
                tid = (a.get("tid") or "").lower()
                has_video = bool(a.get("hasVideo"))
                src = a.get("src") or ""
                v_src = a.get("vSrc") or ""
                if expect == "video":
                    # tid 含 "video" 不足以命中：muse 会先把 data-testid 标成
                    # ...-presentation-video，此时 <video> 可能尚未挂上，_ATT_JS 的
                    # primary = v || img 会退回封面 img，src/w/h 全是静帧。
                    # 只认真正的视频源（vSrc / hasVideo / 视频扩展名）。
                    # 2026-12-13 起新版页面在聊天里只画封面（data-hatch-video-wrapper，
                    # <video> 要点开查看器才挂载）：这类附件先收为候选，真源由查看器取。
                    is_match = (
                        has_video
                        or bool(v_src)
                        or src.endswith((".mp4", ".webm", ".mov"))
                        or bool(a.get("videoWrapper"))
                    )
                else:
                    is_match = ("image" in tid) or (not has_video and not src.endswith((".mp4", ".webm", ".mov")))
                if is_match:
                    matching_atts.append(a)

            att = matching_atts[-1] if matching_atts else None
            if att:
                src = att.get("src") or ""
                v_src = att.get("vSrc") or ""
                w = att.get("w", 0) or 0
                h = att.get("h", 0) or 0
                # 视频任务禁止用封面 src 冒充成品；无 vSrc 时仅接受显式视频后缀的 src
                if expect == "video":
                    check_src = v_src if v_src else (
                        src if src.endswith((".mp4", ".webm", ".mov")) else ""
                    )
                else:
                    check_src = src
                if check_src and check_src not in baseline_sources:
                    if w > 0 and h > 0:
                        return att
                    if check_src == stable_src:
                        stable_n += 1
                    else:
                        stable_src, stable_n = check_src, 0
                    if stable_n >= 1:
                        return att
                elif (expect == "video" and not check_src and att.get("videoWrapper")
                      and src and src not in baseline_sources
                      and time.time() >= viewer_retry_at):
                    # 聊天里只有封面：点开查看器取真正的 <video> 源，绝不拿封面冒充成品。
                    viewer_retry_at = time.time() + 20.0
                    resolved = self._open_video_viewer(src)
                    if resolved:
                        found = dict(att)
                        found.update({"vSrc": resolved["src"], "w": resolved["w"],
                                      "h": resolved["h"], "viewer": True})
                        return found
            elapsed = time.time() - t_start
            cur_cnt = base_agent_cnt
            cur_txt = ""
            has_stop = False
            tail = ""
            try:
                st_raw = self.page.js("""(function(){
                    var bs=[].slice.call(document.querySelectorAll('div[class*="hatch-chat-groupable-bubble"]'))
                        .filter(function(b){return /hatch-agent-bubble-bg/.test(b.className||'');});
                    var lastTxt = bs.length ? (bs[bs.length-1].innerText||'').trim() : '';
                    var hasStop = !!(document.querySelector('[data-testid="hatch-composer-stop-button"]')
                        || document.querySelector('button[aria-label*="Stop" i]')
                        || document.querySelector('button[aria-label*="停止"]'));
                    var tail = document.body ? (document.body.innerText||'').slice(-1200) : '';
                    return JSON.stringify({cnt: bs.length, txt: lastTxt, stop: hasStop, tail: tail,
                        path: location.pathname || '', href: location.href || ''});
                })()""")
                st = json.loads(st_raw) if st_raw else {}
            except Exception:
                st = {}
            tail = st.get("tail") or ""
            cur_cnt = int(st.get("cnt") or 0)
            cur_txt = st.get("txt") or ""
            has_stop = bool(st.get("stop"))
            path = st.get("path") or ""
            seen_stop = seen_stop or has_stop
            state = (cur_cnt, cur_txt, len(atts), has_stop, path)
            if previous_state is None or state != previous_state:
                last_activity = time.time()
                previous_state = state

            if on_progress:
                milestone = 25 if seen_stop else 20
                if cur_cnt > base_agent_cnt:
                    milestone = 40
                if milestone > progress_sent:
                    try:
                        on_progress(milestone)
                        progress_sent = milestone
                    except Exception:
                        pass

            # COOL AI 2026-11-08：发出 25 秒后模型毫无回复、输入框里还留着附件 / 文字 = 这条消息没发出去。
            # 补点一次发送；60 秒仍没发出就报错，交给外层换号重试（以前要干等到总超时 10 分钟）。
            if elapsed > 25.0 and cur_cnt == base_agent_cnt:
                unsent = self._composer_unsent()
                if unsent and not resent:
                    resent = True
                    log.warning("提示词发出 %.0f 秒后仍在输入框（%s），补点一次发送", elapsed, unsent)
                    self._click_send()
                elif unsent and elapsed > 60.0:
                    raise MuseGenerationError("提示词没有发出去（%s 仍在输入框里），终止等待并换号重试" % unsent)

            if re.search(r"额度不足|积分不足|out of credits|达到上限|token limit", tail, re.I):
                raise MuseGenerationError("账号额度不足")
            # A Stop button is also shown for messages never acknowledged by the gateway.
            if elapsed > 30.0 and cur_cnt == base_agent_cnt and re.search(
                    r"Still sending|Delivery not confirmed|正在发送|未确认送达", tail, re.I):
                raise MuseGenerationError(
                    "提示词未成功送达后端（Still sending / Delivery not confirmed），终止等待并重试")

            # 新版 muse 在会话没有 MuseGate 视频连接时，助手会只回一段文字并给出选项
            # （「等 Muse 通道可用再生成…」/「仅本次改用内置通道生成…」），不点就永远等不到附件。
            # 视频任务里自动点「内置通道」，点了之后继续等真正的视频。
            if (expect == "video" and option_clicks < 3 and cur_cnt > base_agent_cnt
                    and cur_txt and not has_stop and len(atts) <= base_att_cnt):
                if cur_txt == option_txt:
                    option_stable += 1
                else:
                    option_txt, option_stable = cur_txt, 0
                if option_stable >= 3 and time.time() >= option_retry_at:
                    option_retry_at = time.time() + 3.0
                    clicked = self._click_builtin_option()
                    if clicked:
                        option_clicks += 1
                        option_txt, option_stable = "", 0
                        last_txt, txt_stable = "", 0
                        refusal_last, refusal_stable = "", 0
                        log.info("【视频通道】助手只回了文字并给出通道选项，已自动点击: %s", clicked)
            else:
                option_txt, option_stable = "", 0

            refusal_source = cur_txt if cur_cnt > base_agent_cnt else (
                tail if seen_stop and not has_stop and elapsed > 20.0 else "")
            refusal = self._media_refusal_text(refusal_source, expect)
            if refusal and not has_stop and len(atts) <= base_att_cnt:
                if refusal == refusal_last:
                    refusal_stable += 1
                else:
                    refusal_last, refusal_stable = refusal, 0
                if refusal_stable >= 4 and elapsed > 8.0:
                    raise MuseModelRefusalError(f"模型未生成媒体，仅返回文本: {refusal}")
            else:
                refusal_last, refusal_stable = "", 0

            if cur_cnt > base_agent_cnt and cur_txt and not has_stop and len(atts) <= base_att_cnt:
                # Media-status text can precede a real attachment; do not fail on it.
                is_media_report = self._media_status_pending(cur_txt)
                if not is_media_report:
                    if cur_txt == last_txt:
                        txt_stable += 1
                    else:
                        last_txt, txt_stable = cur_txt, 0
                    if txt_stable >= 15 and elapsed > 8.0:
                        clean = self._clean_model_text(cur_txt)
                        if self._media_service_busy(cur_txt):
                            raise MuseServiceBusyError(
                                f"Muse 媒体服务暂时不可用（上游过载/503），本次未生成媒体: {clean}")
                        raise MuseModelRefusalError(
                            f"模型未生成媒体，仅返回文本: {clean}")
                else:
                    txt_stable = 0
            else:
                txt_stable = 0

            # Muse accepted the click but never created a thread. Requiring a completed
            # Stop-button lifecycle, an idle page, no messages/attachments and /thread/new
            # avoids treating ordinary long video rendering as failure.
            if (expect == "video" and seen_stop and not has_stop
                    and path.rstrip("/").endswith("/thread/new")
                    and cur_cnt <= base_agent_cnt and len(atts) <= base_att_cnt
                    and elapsed >= 180.0 and time.time() - last_activity >= 90.0):
                raise MuseGenerationError(
                    "Muse 未建立视频任务线程，页面在提交结束后持续无响应（已提前停止等待）")
        return None

    # ---------------- 视频查看器 / 通道选项 ----------------
    # 2026-12-13 起 muse 聊天里的视频附件只画封面（data-hatch-video-ready="false"，
    # 里面只有 <img>），<video> 要点开查看器（role=dialog）才挂载。封面绝不能当成品交付，
    # 所以这里点开查看器、等对话框里出现真正可播放的 <video> 再返回它的源。
    _OPEN_VIDEO_VIEWER_JS = r"""(function(src){
      var img=[...document.querySelectorAll('img')].find(function(m){return (m.currentSrc||m.src||'')===src;});
      if(!img) return 'no-poster';
      var box=img.closest('[data-testid^="hatch-chat-attachment-presentation-"]');
      var b=img.closest('button,[role=button]');
      if(!b||!box||!box.contains(b)) return 'no-button';
      if(b.disabled||b.getAttribute('aria-disabled')==='true') return 'disabled';
      b.click(); return 'clicked';
    })(%s)"""
    _VIEWER_VIDEO_JS = r"""(function(stale){
      var best=null;
      document.querySelectorAll('video').forEach(function(v){
        var s=v.currentSrc||v.src||'';
        if(!s||stale.indexOf(s)!==-1) return;
        // 只认查看器对话框里的视频：聊天缩略图和侧栏历史预览里的 <video> 都不算
        if(!v.closest('[role=dialog],[aria-modal=true]')) return;
        if(!(v.videoWidth>0)||!(v.videoHeight>0)) return;
        if(!(v.duration>0)||!isFinite(v.duration)) return;
        var area=v.videoWidth*v.videoHeight;
        if(!best||area>best.area) best={src:s,w:v.videoWidth,h:v.videoHeight,area:area,dur:v.duration};
      });
      return JSON.stringify(best);
    })(%s)"""
    _DIALOG_VIDEO_SRCS_JS = (
        "JSON.stringify([].slice.call(document.querySelectorAll("
        "'[role=dialog] video,[aria-modal=true] video')).map(function(v){"
        "return v.currentSrc||v.src||'';}))"
    )

    def _open_video_viewer(self, poster_src: str, timeout: float = 25.0) -> dict | None:
        """点开视频封面，在查看器里等真正可播放的 <video>；取不到就关掉查看器返回 None。"""
        if not self.page:
            return None
        # 上一个任务若残留了查看器，它里面的旧视频不算本次结果
        try:
            stale_raw = self.page.js(self._DIALOG_VIDEO_SRCS_JS)
            stale = json.loads(stale_raw) if stale_raw else []
        except Exception:  # noqa: BLE001
            stale = []
        try:
            opened = self.page.js(self._OPEN_VIDEO_VIEWER_JS % json.dumps(poster_src))
        except Exception as exc:  # noqa: BLE001
            opened = "error: %s" % type(exc).__name__
        if opened != "clicked":
            log.warning("视频附件只有封面，没能打开查看器（%s）", opened)
            return None
        best, stable = None, 0
        deadline = time.time() + timeout
        while time.time() < deadline:
            time.sleep(0.5)
            try:
                raw = self.page.js(self._VIEWER_VIDEO_JS % json.dumps(stale))
                cur = json.loads(raw) if raw else None
            except Exception:  # noqa: BLE001
                cur = None
            if not cur:
                continue
            if best and cur["src"] == best["src"]:
                stable += 1
            else:
                best, stable = cur, 0
            if stable >= 2:     # 同一个视频源稳定出现约 1 秒：已可取回
                break
        if not best:
            self._close_viewer()
            log.warning("查看器里没有出现可播放的视频，继续等待")
            return None
        return best

    _BUILTIN_OPTION_JS = r"""(function(){
      var bs=[].slice.call(document.querySelectorAll('div[class*="hatch-chat-groupable-bubble"]'))
        .filter(function(b){return /hatch-agent-bubble-bg/.test(b.className||'');});
      if(!bs.length) return '';
      var last=bs[bs.length-1];
      function txt(e){return (e.innerText||e.textContent||'').replace(/\s+/g,' ').trim();}
      var cands=[].slice.call(last.querySelectorAll(
        'button,a,[role="button"],[role="option"],[role="menuitem"],[tabindex]'));
      var hits=cands.filter(function(e){
        var t=txt(e);
        if(!t||t.length>160) return false;
        if(!e.getClientRects().length) return false;
        if(/MuseGate|不接|没接|待生成清单|拒绝|不要用|不用内置/.test(t)) return false;
        return /内置|built[-\s]?in/i.test(t);
      });
      // 只点最深的命中元素，避免点到包住选项的大容器
      var best=hits.filter(function(e){return !hits.some(function(o){return o!==e&&e.contains(o);});})[0];
      if(!best) return '';
      if(best.disabled||best.getAttribute('aria-disabled')==='true') return 'disabled';
      var r=best.getBoundingClientRect();
      best.click();
      return JSON.stringify({t:txt(best), x:r.left+r.width/2, y:r.top+r.height/2});
    })()"""
    _ACTIVITY_JS = (
        "(function(){"
        "var bs=[].slice.call(document.querySelectorAll("
        "'div[class*=\"hatch-chat-groupable-bubble\"]'))"
        ".filter(function(b){return /hatch-agent-bubble-bg/.test(b.className||'');});"
        "var lastTxt=bs.length?(bs[bs.length-1].innerText||''):'';"
        "var stop=!!(document.querySelector('[data-testid=\"hatch-composer-stop-button\"]')"
        "||document.querySelector('button[aria-label*=\"Stop\" i]')"
        "||document.querySelector('button[aria-label*=\"停止\"]'));"
        "return JSON.stringify({cnt:bs.length,len:lastTxt.length,stop:stop});})()"
    )

    def _click_builtin_option(self) -> str:
        """助手气泡里出现「改用内置通道」类选项时点它；返回被点的文字，没有则返回空串。"""
        if not self.page:
            return ""
        try:
            before = self.page.js(self._ACTIVITY_JS) or ""
            raw = self.page.js(self._BUILTIN_OPTION_JS) or ""
        except Exception as exc:  # noqa: BLE001
            log.debug("builtin option click: %s", exc)
            return ""
        if not raw or raw == "disabled":
            return ""
        try:
            info = json.loads(raw)
        except Exception:  # noqa: BLE001
            return ""
        label = (info.get("t") or "").strip()
        time.sleep(1.5)
        try:
            after = self.page.js(self._ACTIVITY_JS) or ""
        except Exception:  # noqa: BLE001
            after = before
        if after == before and info.get("x") is not None:
            # JS click 没触发 React 事件：按坐标补一次真实鼠标点击
            try:
                for kind in ("mousePressed", "mouseReleased"):
                    self.page.send("Input.dispatchMouseEvent",
                                   {"type": kind, "x": info["x"], "y": info["y"],
                                    "button": "left", "clickCount": 1})
            except Exception as exc:  # noqa: BLE001
                log.debug("builtin option real click: %s", exc)
            time.sleep(1.0)
        return label or "内置通道"

    @staticmethod
    def _clean_model_text(text: str, limit: int = 240) -> str:
        clean = re.sub(r"\s+", " ", text or "").strip()
        return clean[:limit]

    @staticmethod
    def _media_status_pending(text: str) -> bool:
        """A success claim can precede an attachment; it is never delivery proof."""
        if re.search(
                r"(?:未|没(?:有)?|无法|不能|未能)[^。！？!?\n]{0,16}(?:生成|制作|提供|完成)|"
                r"(?:生成|制作|渲染|处理)[^。！？!?\n]{0,12}(?:失败|未成功)|"
                r"\b(?:not|never|hasn['’]t|wasn['’]t|isn['’]t)\s+(?:(?:be|been|successfully)\s+){0,3}"
                r"(?:generated|created|completed|ready)|"
                r"\b(?:no|without)\s+(?:video|clip|image|picture|animation)\b"
                r"[^.\n]{0,60}\b(?:generated|created|ready)|"
                r"\b(?:failed|cannot|can['’]t|could not|couldn['’]t|unable to)\b"
                r"[^.\n]{0,60}\b(?:generat(?:e|ed|ing)|creat(?:e|ed|ing)|render|provide|video|image)\b|"
                r"\b(?:video|image|render|upload)\b[^.\n]{0,32}\bfailed\b",
                text, re.I):
            return False
        return bool(re.search(
            r"\.(?:webp|png|jpe?g|mp4|webm)|imagine_media|deliverable|"
            r"generated\s+.*image|verified\s+generated|artifact|"
            r"(?:^|[。.!！\n])\s*我?已经?按照?[^，,。.!！？?；;\n]{1,48}(?:作为|用作)"
            r"(?:第一帧|首帧)(?:参考图)?生成了?(?:视频)?(?=\s*(?:[，,。.!！；;]|$))|"
            r"^(?:已(?:经)?(?:成功)?生成|生成好了|生成完毕|已完成|做好了)(?:[，。！\s]|$)|"
            r"(?:视频|影片|短片|图片|图像)[^。！？!?\n]{0,40}"
            r"(?:已(?:经)?(?:成功)?生成|生成(?:成功|好了|完毕|完成)|已(?:经)?完成|做好了)|"
            r"(?:已(?:经)?(?:成功)?生成|生成好了|生成完毕|已完成|做好了)"
            r"[^。！？!?\n]{0,32}(?:视频|影片|短片|图片|图像)|"
            r"\b(?:video|clip|image|picture|animation)\b[^.\n]{0,60}"
            r"\b(?:generated|created|rendered|completed|ready)\b|"
            r"\b(?:generated|created|rendered|completed)\b[^.\n]{0,32}"
            r"\b(?:video|clip|image|picture|animation)\b", text, re.I))

    # Muse's agent reports its own media-backend outages in prose, e.g.
    # "视频服务那边暂时过载了（503）" / "视频生成服务暂时不可用" / "video service is overloaded".
    _SERVICE_BUSY_RE = re.compile(
        r"(?:\b50[234]\b|过载|超载|繁忙|拥挤|"
        r"(?:服务|接口|后端|那边)[^。！？!?\n]{0,12}(?:暂时)?(?:不可用|无法使用|出错|返回(?:了)?(?:错误|不可用))|"
        r"暂时不可用|暂不可用|"
        r"\boverload(?:ed)?\b|\btemporarily unavailable\b|\bservice unavailable\b|"
        r"\b(?:service|server|backend)\b[^.\n]{0,40}\b(?:unavailable|down|busy|error)\b)",
        re.I)
    # Content/policy/region problems are not transient even if the reply also says "try again".
    _SERVICE_BUSY_EXCLUDE_RE = re.compile(
        r"国家|地区|country|region|违规|政策|policy|安全|safety|不允许|not allowed|"
        r"额度|积分|credits?\b|quota|上限|limit reached",
        re.I)

    @classmethod
    def _media_service_busy(cls, text: str) -> bool:
        """True only when the reply blames a temporary outage of Muse's media service."""
        clean = cls._clean_model_text(text, limit=2000)
        if not clean or cls._SERVICE_BUSY_EXCLUDE_RE.search(clean):
            return False
        return bool(cls._SERVICE_BUSY_RE.search(clean))

    @classmethod
    def _media_refusal_text(cls, text: str, expect: str) -> str:
        """Return only an explicit media refusal line, never an arbitrary page tail."""
        if not text:
            return ""
        patterns = [
            r"^(?:没生成成|视频没生成成功|视频未生成成功|视频生成失败)[^\n]{0,240}"
            r"(?:国家|地区|country|region)[^\n]{0,160}(?:不支持|不可用|无法|not available|unavailable|not supported)",
            r"^(?:could not|couldn't|cannot|can't|unable to)[^\n]{0,120}video[^\n]{0,160}"
            r"(?:country|region|not available|unavailable|not supported)",
        ] if expect == "video" else [
            r"^(?:图片没生成成功|图片未生成成功|图片生成失败|无法生成图片)",
            r"^(?:could not|couldn't|cannot|can't|unable to)[^\n]{0,120}image",
        ]
        for line in reversed((text or "").splitlines()):
            clean = cls._clean_model_text(line)
            if clean and any(re.search(pattern, clean, re.I) for pattern in patterns):
                return clean
        return ""

    # ---------------- 取字节 ----------------
    _EXTRACT_JS = r"""
    (async function(src, expect){
      try{
        var u = src;
        if(!u) return JSON.stringify({ok:false,err:'no-media-src'});
        var r = await fetch(u);
        if(!r.ok) return JSON.stringify({ok:false,err:'media-http-'+r.status});
        var b = await r.blob();
        var ab = await b.arrayBuffer();
        var bytes = new Uint8Array(ab);
        var s = '';
        for(var i=0; i<bytes.length; i+=65536){
          s += String.fromCharCode.apply(null, bytes.subarray(i, i+65536));
        }
        return JSON.stringify({ok:true, mime:b.type||'', size:b.size, url:u, b64:btoa(s)});
      }catch(e){
        return JSON.stringify({ok:false, err:String(e)});
      }
    })(%s, %s)
    """

    # ---------------- 文本 / 代码对话 ----------------
    _IMG_FILTER_JS = (
        "function __m2aIsNoiseImg(el,src){"
        "if(!src)return true;"
        "if(/^data:image\\/svg\\+xml/i.test(src)||/\\.svg(?:$|[?#])/i.test(src))return true;"
        "if(el.closest&&el.closest('nav,aside,[role=\"navigation\"],form,[class*=\"chat-user-bubble\"]'))return true;"
        "var cls=(el.className&&typeof el.className==='string')?el.className:'';"
        "var alt=(el.getAttribute&&el.getAttribute('alt')||'').trim();"
        "var meta=(src+' '+cls+' '+alt).toLowerCase();"
        "if(/(?:^|[^a-z])(avatar|emoji|favicon|sprite|spinner|loader)(?:[^a-z]|$)|s2\\/favicons|\\/favicons?\\//i.test(meta))return true;"
        "var nw=el.naturalWidth||0,nh=el.naturalHeight||0;"
        "var r=el.getBoundingClientRect?el.getBoundingClientRect():{width:0,height:0};"
        "var rw=r.width||el.width||0,rh=r.height||el.height||0;"
        "if(nw>0&&nh>0){if(Math.max(nw,nh)<80||Math.min(nw,nh)<48)return true;}"
        "else if(rw>0&&rh>0){if(Math.max(rw,rh)<80||Math.min(rw,rh)<48)return true;}"
        "else{return true;}"
        "return false;"
        "}"
        "function __m2aCleanAlt(el){"
        "var alt=(el.getAttribute&&el.getAttribute('alt')||'').replace(/[\\[\\]\\r\\n]+/g,' ').replace(/\\s+/g,' ').trim();"
        "return alt||'image';"
        "}"
    )
    _DOM_TO_MD_HELPER = (
        _IMG_FILTER_JS +
        "function __m2aMd(root){"
        "function walk(n,inPre){"
        "if(!n)return '';"
        "if(n.nodeType===3){return inPre?(n.nodeValue||''):(n.nodeValue||'').replace(/[\\t\\r\\n]+/g,' ');}"
        "if(n.nodeType!==1)return '';"
        "var tag=(n.tagName||'').toLowerCase();"
        "if(tag==='button'||tag==='svg'||tag==='style'||tag==='script'||tag==='noscript')return '';"
        "if((n.getAttribute&&n.getAttribute('role')==='button')||(n.getAttribute&&n.getAttribute('aria-hidden')==='true'))return '';"
        "if(tag==='img'){"
        "var src=(n.currentSrc||n.getAttribute('src')||n.src||'').trim();"
        "if(!src||__m2aIsNoiseImg(n,src))return '';"
        "if(/^https?:\\/\\//i.test(src)&&!/^https?:\\/\\/([^\\/]*\\.)?(muse\\.ai|meta\\.ai|fbcdn\\.net)(\\/|$)/i.test(src)){"
        "return '\\n!['+__m2aCleanAlt(n)+']('+src+')\\n';"
        "}"
        "return '';"
        "}"
        "if(tag==='br')return '\\n';"
        "if(tag==='pre'){"
        "var code=n.innerText||'';"
        "return '\\n```\\n'+code.replace(/^\\n+|\\n+$/g,'')+'\\n```\\n';"
        "}"
        "var out='';"
        "for(var c=n.firstChild;c;c=c.nextSibling)out+=walk(c,inPre);"
        "if(tag==='code'){var t=out.trim();return t?('`'+t+'`'):'';}"
        "if(tag==='strong'||tag==='b'){var t=out.trim();return t?('**'+t+'**'):'';}"
        "if(tag==='em'||tag==='i'){var t=out.trim();return t?('*'+t+'*'):'';}"
        "if(tag==='a'){"
        "var href=(n.getAttribute&&n.getAttribute('href'))||'';"
        "var t=out.trim();"
        "if(/^https?:\\/\\//i.test(href)){return (t&&t!==href)?('['+t+']('+href+')'):href;}"
        "return out;"
        "}"
        "if(/^h[1-6]$/.test(tag)){var t=out.trim();return t?('\\n\\n**'+t+'**\\n'):'';}"
        "if(tag==='li'){var t=out.trim();return t?('\\n- '+t):'';}"
        "if(tag==='p'||tag==='blockquote'||tag==='ul'||tag==='ol'||tag==='tr'){return '\\n'+out.trim()+'\\n';}"
        "if(tag==='div'){return '\\n'+out+'\\n';}"
        "return out;"
        "}"
        "return walk(root,false)"
        ".replace(/[ \\t]+\\n/g,'\\n')"
        ".replace(/\\n[ \\t]+/g,'\\n')"
        ".replace(/\\n{3,}/g,'\\n\\n')"
        ".trim();"
        "}"
    )
    _CHAT_IMAGES_JS = (
        "(function(baseBubbleCount){"
        + _IMG_FILTER_JS +
        "var out=[];var seen=new Set();var pending=false;"
        "function pushImg(el,attTid){"
        "if(!el)return;"
        "var src=(el.currentSrc||el.getAttribute('src')||el.src||'').trim();"
        "if(!el.complete||(!el.naturalWidth&&!el.naturalHeight)){pending=true;}"
        "if(!src||seen.has(src)||__m2aIsNoiseImg(el,src))return;"
        "seen.add(src);"
        "out.push({src:src,alt:__m2aCleanAlt(el),w:el.naturalWidth||0,h:el.naturalHeight||0,att_tid:attTid||''});"
        "}"
        "var scope=document.querySelector('main,[class*=\"chat-scroll\"],[class*=\"hatch-chat-scroll\"]')||document.body;"
        "var bs=[].slice.call(scope.querySelectorAll('div[class*=\"hatch-chat-groupable-bubble\"]'))"
        ".filter(function(b){return /hatch-agent-bubble-bg/.test(b.className||'');});"
        "var startIdx=(baseBubbleCount>0&&baseBubbleCount<bs.length)?baseBubbleCount:Math.max(0,bs.length-1);"
        "for(var i=startIdx;i<bs.length;i++){"
        "bs[i].querySelectorAll('img').forEach(function(img){"
        "var box=img.closest('[data-testid^=\"hatch-chat-attachment-presentation-\"]');"
        "pushImg(img,box?(box.getAttribute('data-testid')||''):'');"
        "});"
        "}"
        "document.querySelectorAll('[data-testid^=\"hatch-chat-attachment-presentation-\"]').forEach(function(box){"
        "if(box.closest('form,[class*=\"chat-user-bubble\"],[class*=\"group/msg\"]'))return;"
        "var tid=box.getAttribute('data-testid')||'';"
        "var imgs=box.querySelectorAll('img');"
        "if(!imgs.length){pending=true;}"
        "imgs.forEach(function(img){pushImg(img,tid);});"
        "});"
        "return JSON.stringify({items:out,pending:pending});"
        "})(%d)"
    )
    _AGENT_TEXT_JS = (
        "(function(){"
        + _DOM_TO_MD_HELPER +
        "var bs=[].slice.call(document.querySelectorAll("
        "'div[class*=\"hatch-chat-groupable-bubble\"]'));"
        "for(var i=bs.length-1;i>=0;i--){"
        "var cs=bs[i].className||'';"
        "if(/hatch-agent-bubble-bg/.test(cs))return __m2aMd(bs[i])||'';}"
        "return '';})()"
    )
    _USER_COUNT_JS = (
        "(function(){"
        "var bs=[].slice.call(document.querySelectorAll("
        "'div[class*=\"hatch-chat-groupable-bubble\"]'));"
        "var n=0;for(var i=0;i<bs.length;i++){"
        "if(/chat-user-bubble/.test(bs[i].className||''))n++;}"
        "return String(n);})()"
    )
    _AGENT_COUNT_JS = (
        "(function(){"
        "var bs=[].slice.call(document.querySelectorAll("
        "'div[class*=\"hatch-chat-groupable-bubble\"]'));"
        "var n=0;for(var i=0;i<bs.length;i++){"
        "if(/hatch-agent-bubble-bg/.test(bs[i].className||''))n++;}"
        "return String(n);})()"
    )
    _POLL_CHAT_JS = (
        "(function(){"
        + _DOM_TO_MD_HELPER +
        "var els=[...document.querySelectorAll('*')].filter(function(e){"
        "var s=getComputedStyle(e);"
        "return (s.overflowY==='auto'||s.overflowY==='scroll')&&e.scrollHeight>e.clientHeight+100;});"
        "els.sort(function(a,b){return b.scrollHeight-a.scrollHeight;});"
        "if(els[0])els[0].scrollTop=els[0].scrollHeight;"
        "var scope=document.querySelector('main,[class*=\"chat-scroll\"],[class*=\"hatch-chat-scroll\"]')||document.body;"
        "var bs=[].slice.call(scope.querySelectorAll('div[class*=\"hatch-chat-groupable-bubble\"]'))"
        ".filter(function(b){return /hatch-agent-bubble-bg/.test(b.className||'');});"
        "var nonEmpty=bs.map(function(b){return __m2aMd(b);}).filter(function(t){return t.length>0;});"
        "var txt=nonEmpty.length?nonEmpty[nonEmpty.length-1]:'';"
        "var stop=!!(document.querySelector('[data-testid=\"hatch-composer-stop-button\"]')"
        "||document.querySelector('button[aria-label*=\"Stop\" i]')"
        "||document.querySelector('button[aria-label*=\"停止\"]'));"
        "return JSON.stringify({cnt:nonEmpty.length,total:bs.length,txt:txt,stop:stop});})()"
    )

    def _agent_text(self) -> str:
        """最后一个助手气泡的文本（取不到就返回空串）。"""
        try:
            return (self.page.js(self._AGENT_TEXT_JS) or "").strip()
        except Exception:  # noqa: BLE001
            return ""

    def _agent_count(self) -> int:
        try:
            return int(self.page.js(self._AGENT_COUNT_JS) or 0)
        except Exception:  # noqa: BLE001
            return 0

    def _user_count(self) -> int:
        try:
            return int(self.page.js(self._USER_COUNT_JS) or 0)
        except Exception:  # noqa: BLE001
            return 0

    def _poll_chat(self) -> tuple[int, str, bool]:
        try:
            raw = self.page.js(self._POLL_CHAT_JS)
            if raw:
                d = json.loads(raw)
                return int(d.get("cnt") or 0), (d.get("txt") or "").strip(), bool(d.get("stop"))
        except Exception:
            pass
        return 0, "", False

    def _current_thread_id(self) -> str | None:
        if not getattr(self, "page", None):
            return None
        try:
            path = str(self.page.js("window.location.pathname || ''") or "")
        except Exception:
            return None
        m = re.search(r"/thread/([^/?#]+)", path)
        if m:
            tid = m.group(1).strip()
            if tid and tid != "new":
                return tid
        return None

    def chat_stream(self, cookies: dict, prompt: str, expires: dict | None = None,
                    timeout: int | None = None, account_id: str | None = None,
                    stop_event=None, reference_images: list[str] | None = None,
                    thread_id: str | None = None, thread_sink=None,
                    thread_title: str | None = None, approval_sink=None):
        """发一条消息，流式 yield 增量文本。

        reference_images 非空时先把图片附件传进输入框（复用生图的参考素材管线），
        回复结束/中断后清理临时文件；纯文本调用保持原路径、零额外开销。
        """
        timeout = int(timeout or getattr(self.cfg, "chat_timeout", 300))
        self.ensure_page(cookies, expires, account_id=account_id)
        self.reset_thread(for_chat=True, thread_id=thread_id)
        refs = list(reference_images or [])
        upload = self._attach_images(refs) if refs else None
        try:
            yield from self._chat_stream_turn(prompt, timeout, stop_event, approval_sink=approval_sink)
        finally:
            tid = self._current_thread_id()
            if thread_sink and tid:
                try:
                    thread_sink(tid)
                except Exception:
                    pass
            desired_title = (thread_title or "").strip()
            if desired_title and tid and (not stop_event or not stop_event.is_set()):
                try:
                    self._rename_thread_on_current_page(tid, desired_title, timeout=15.0)
                except Exception as exc:
                    log.warning("对话结束后自动重命名会话 %s 失败: %s", tid, exc)
            if upload:
                shutil.rmtree(upload["dir"], ignore_errors=True)

    _FIND_HATCH_RPC_JS = """
            function findRpc(root) {
                if (!root) return null;
                var fk = Object.keys(root).find(function(k){
                    return k.indexOf('__reactFiber$') === 0 || k.indexOf('__reactContainer$') === 0;
                });
                var start = fk ? root[fk] : null;
                if (!start) return null;
                var stack = [start];
                var seen = new Set();
                while (stack.length) {
                    var f = stack.pop();
                    if (!f || seen.has(f)) continue;
                    seen.add(f);
                    var mp = f.memoizedProps;
                    if (mp && mp.value && typeof mp.value === 'object'
                        && typeof mp.value.sendRequest === 'function'
                        && 'gatewayUrl' in mp.value) {
                        return mp.value;
                    }
                    if (f.child) stack.push(f.child);
                    if (f.sibling) stack.push(f.sibling);
                }
                return null;
            }
            var rpc = findRpc(document.body) || findRpc(document.documentElement) || findRpc(document.getElementById('__next'));
            if (!rpc) {
                var els = document.querySelectorAll('body > div, [data-hatch-shell-hydration-state], main');
                for (var i = 0; i < els.length && !rpc; i++) rpc = findRpc(els[i]);
            }
    """

    _VALID_APPROVAL_DECISIONS = (
        "allow_once",
        "allow_session",
        "allow_always",
        "deny",
        "deny_always",
    )

    @staticmethod
    def _normalize_approval(item: dict) -> dict:
        trace = item.get("runtime_request_trace")
        if not isinstance(trace, dict):
            trace = {}
        return {
            "approval_id": item.get("approval_id") or "",
            "display_name": item.get("display_name") or item.get("connector_name") or "Muse Action",
            "action_label": item.get("action_label") or "",
            "approval_phrase": item.get("approval_phrase") or "",
            "rich_explanation": item.get("rich_explanation") or "",
            "payload_preview": item.get("payload_preview") or "",
            "reason": item.get("reason") or "",
            "decision_options": list(item.get("decision_options") or ["allow_once", "deny"]),
            "message_revision": item.get("message_revision"),
            "thread_id": trace.get("thread_id") or item.get("thread_id"),
            "requested_at_ms": item.get("requested_at_ms"),
            "request_expires_at_ms": item.get("request_expires_at_ms"),
            "requester_source": item.get("requester_source") or "",
        }

    def _list_pending_approvals_on_current_page(self, timeout: float = 10.0) -> list[dict]:
        """在当前已就绪的 muse.ai 页面内通过 HatchRpc 调用 egress.approvals。"""
        js = f"""(async function(){{
            {self._FIND_HATCH_RPC_JS}
            if (!rpc) {{
                return JSON.stringify({{ok: false, error: 'HatchRpc context not found in page'}});
            }}
            try {{
                if (!rpc.isReady && typeof rpc.ensureLiveConnection === 'function') {{
                    await rpc.ensureLiveConnection();
                }}
                var res = await rpc.sendRequest('egress.approvals', {{}});
                var pending = (res && Array.isArray(res.pending)) ? res.pending : [];
                return JSON.stringify({{ok: true, emitted_at_ms: (res && res.emitted_at_ms) || null, pending: pending}});
            }} catch (e) {{
                return JSON.stringify({{ok: false, error: (e && e.message) ? String(e.message) : String(e)}});
            }}
        }})()"""

        raw = self.page.js(js, await_promise=True, timeout=float(timeout))
        try:
            data = json.loads(raw) if isinstance(raw, str) else (raw if isinstance(raw, dict) else {})
        except Exception:
            data = {"ok": False, "error": f"invalid rpc response: {raw!r}"}
        if not data.get("ok"):
            raise MuseGenerationError(data.get("error") or "获取待审批列表失败")
        pending = data.get("pending") or []
        return [self._normalize_approval(x) for x in pending if isinstance(x, dict)]

    def _decide_approval_on_current_page(self, approval_id: str, decision: str = "allow_once",
                                         expected_message_revision: int | None = None,
                                         timeout: float = 15.0) -> dict:
        """在当前已就绪的 muse.ai 页面内通过 HatchRpc 调用 egress.approval.decide。"""
        aid = (approval_id or "").strip()
        dec = (decision or "allow_once").strip()
        if not aid:
            raise ValueError("approval_id 不能为空")
        if dec not in self._VALID_APPROVAL_DECISIONS:
            raise ValueError(f"不支持的 decision: {dec}")

        payload = {"approval_id": aid, "decision": dec}
        if expected_message_revision is not None:
            payload["expected_message_revision"] = int(expected_message_revision)

        js = f"""(async function(){{
            var payload = {json.dumps(payload)};
            {self._FIND_HATCH_RPC_JS}
            if (!rpc) {{
                return JSON.stringify({{ok: false, error: 'HatchRpc context not found in page'}});
            }}
            try {{
                if (!rpc.isReady && typeof rpc.ensureLiveConnection === 'function') {{
                    await rpc.ensureLiveConnection();
                }}
                var res = await rpc.sendRequest('egress.approval.decide', payload);
                if (!res || typeof res.approval !== 'object' || res.approval === null) {{
                    return JSON.stringify({{ok: false, error: 'egress.approval.decide returned empty approval', raw: res || null}});
                }}
                return JSON.stringify({{ok: true, approval: res.approval}});
            }} catch (e) {{
                return JSON.stringify({{ok: false, error: (e && e.message) ? String(e.message) : String(e)}});
            }}
        }})()"""

        raw = self.page.js(js, await_promise=True, timeout=float(timeout))
        try:
            data = json.loads(raw) if isinstance(raw, str) else (raw if isinstance(raw, dict) else {})
        except Exception:
            data = {"ok": False, "error": f"invalid rpc response: {raw!r}"}
        if not data.get("ok"):
            raise MuseGenerationError(data.get("error") or f"审批操作失败 ({aid})")
        approval = data.get("approval")
        return {
            "ok": True,
            "approval_id": aid,
            "decision": dec,
            "approval": self._normalize_approval(approval) if isinstance(approval, dict) else approval,
        }

    def list_approvals(self, cookies: dict, expires: dict | None = None,
                       timeout: int = 30, account_id: str | None = None) -> list[dict]:
        """获取当前账号所有待审批（egress.approvals）任务。"""
        timeout = max(10, int(timeout or 30))
        self.ensure_page(cookies, expires, account_id=account_id)
        if not self._wait_ws_ready(self.page, timeout=min(15.0, float(timeout))):
            raise MuseGenerationError("muse.ai WebSocket 未就绪，无法获取待审批列表")
        return self._list_pending_approvals_on_current_page(timeout=float(timeout))

    def decide_approvals(self, cookies: dict, approval_id: str | None = None,
                         decision: str = "allow_once",
                         expected_message_revision: int | None = None,
                         decide_all: bool = False, expires: dict | None = None,
                         timeout: int = 30, account_id: str | None = None) -> dict:
        """通过 HatchRpc 批量或单项执行审批决定（allow_once / allow_session / deny 等）。"""
        dec = (decision or "allow_once").strip()
        if dec not in self._VALID_APPROVAL_DECISIONS:
            raise ValueError(f"不支持的 decision: {dec}")
        aid = (approval_id or "").strip()
        if not decide_all and not aid:
            raise ValueError("必须提供 approval_id 或设置 all=true")

        timeout = max(10, int(timeout or 30))
        self.ensure_page(cookies, expires, account_id=account_id)
        if not self._wait_ws_ready(self.page, timeout=min(15.0, float(timeout))):
            raise MuseGenerationError("muse.ai WebSocket 未就绪，无法执行审批操作")

        if decide_all:
            pending = self._list_pending_approvals_on_current_page(timeout=min(15.0, float(timeout)))
            decided = []
            errors = []
            for item in pending:
                item_id = item.get("approval_id") or ""
                if not item_id:
                    continue
                try:
                    r = self._decide_approval_on_current_page(
                        item_id,
                        decision=dec,
                        expected_message_revision=item.get("message_revision"),
                        timeout=min(15.0, float(timeout)),
                    )
                    decided.append({
                        "approval_id": item_id,
                        "display_name": item.get("display_name") or "",
                        "rich_explanation": item.get("rich_explanation") or "",
                        "decision": dec,
                    })
                except Exception as exc:
                    errors.append({
                        "approval_id": item_id,
                        "display_name": item.get("display_name") or "",
                        "error": str(exc),
                    })
            return {
                "ok": len(errors) == 0,
                "decision": dec,
                "count": len(decided),
                "decided": decided,
                "errors": errors,
            }

        rev = expected_message_revision
        matched_item = None
        if rev is None:
            try:
                for item in self._list_pending_approvals_on_current_page(timeout=min(10.0, float(timeout))):
                    if item.get("approval_id") == aid:
                        matched_item = item
                        rev = item.get("message_revision")
                        break
            except Exception:
                pass
        res = self._decide_approval_on_current_page(
            aid, decision=dec, expected_message_revision=rev, timeout=float(timeout)
        )
        return {
            "ok": True,
            "decision": dec,
            "count": 1,
            "decided": [{
                "approval_id": aid,
                "display_name": (matched_item or {}).get("display_name")
                                or (res.get("approval") or {}).get("display_name") or "",
                "rich_explanation": (matched_item or {}).get("rich_explanation")
                                    or (res.get("approval") or {}).get("rich_explanation") or "",
                "decision": dec,
            }],
            "errors": [],
            "approval": res.get("approval"),
        }

    def _rename_thread_on_current_page(self, thread_id: str, title: str,
                                       timeout: float = 20.0) -> dict:
        """在当前已就绪的 muse.ai 页面内通过 HatchRpc 调用 session.rename。"""
        tid = (thread_id or "").strip()
        new_title = (title or "").strip()
        if not tid or tid == "new":
            raise ValueError("thread_id 不能为空")
        if not new_title:
            raise ValueError("title 不能为空")

        js = f"""(async function(){{
            var tid = {json.dumps(tid)};
            var newTitle = {json.dumps(new_title)};
            {self._FIND_HATCH_RPC_JS}
            if (!rpc) {{
                return JSON.stringify({{ok: false, error: 'HatchRpc context not found in page'}});
            }}
            try {{
                if (!rpc.isReady && typeof rpc.ensureLiveConnection === 'function') {{
                    await rpc.ensureLiveConnection();
                }}
                var res = await rpc.sendRequest('session.rename', {{session_id: tid, title: newTitle}});
                if (!res || res.updated !== true) {{
                    return JSON.stringify({{ok: false, error: 'session.rename did not confirm updated=true', raw: res || null}});
                }}
                return JSON.stringify({{ok: true, thread_id: tid, title: res.title || newTitle, updated: true}});
            }} catch (e) {{
                return JSON.stringify({{ok: false, error: (e && e.message) ? String(e.message) : String(e)}});
            }}
        }})()"""

        raw = self.page.js(js, await_promise=True, timeout=float(timeout))
        try:
            data = json.loads(raw) if isinstance(raw, str) else (raw if isinstance(raw, dict) else {})
        except Exception:
            data = {"ok": False, "error": f"invalid rpc response: {raw!r}"}
        if not data.get("ok"):
            raise MuseGenerationError(data.get("error") or "重命名会话失败")
        return {
            "ok": True,
            "thread_id": tid,
            "title": data.get("title") or new_title,
            "updated": bool(data.get("updated", True)),
        }

    def rename_thread(self, cookies: dict, thread_id: str, title: str,
                      expires: dict | None = None, timeout: int = 30,
                      account_id: str | None = None) -> dict:
        """通过 muse.ai 页面内已建立的 HatchRpc Noise WebSocket 直接调用 session.rename。"""
        tid = (thread_id or "").strip()
        new_title = (title or "").strip()
        if not tid or tid == "new":
            raise ValueError("thread_id 不能为空")
        if not new_title:
            raise ValueError("title 不能为空")

        timeout = max(10, int(timeout or 30))
        self.ensure_page(cookies, expires, account_id=account_id)
        if not self._wait_ws_ready(self.page, timeout=min(15.0, float(timeout))):
            raise MuseGenerationError("muse.ai WebSocket 未就绪，无法重命名会话")
        return self._rename_thread_on_current_page(tid, new_title, timeout=float(timeout))

    @staticmethod
    def _compute_stream_delta(sent: str, cur: str, new_bubble: bool) -> tuple[str, str]:
        """Compute incremental delta without re-emitting the entire bubble on mid-stream DOM shifts."""
        if not cur:
            return "", sent
        if new_bubble:
            return ("\n\n" + cur) if sent else cur, cur
        if not sent:
            return cur, cur
        if cur.startswith(sent):
            return cur[len(sent):], cur
        # Same bubble re-rendered (e.g. markdown closing tags or inline formatting):
        # anchor on the tail of `sent` so we only emit genuinely new suffix text.
        tail_src = sent.rstrip()
        search_from = max(0, len(tail_src) - 160)
        for anchor_len in (32, 20, 12):
            if len(tail_src) >= anchor_len:
                anchor = tail_src[-anchor_len:]
                pos = cur.find(anchor, search_from)
                if pos != -1:
                    delta = cur[pos + len(anchor):]
                    return delta, cur
        if len(cur) > len(sent):
            return cur[len(sent):], cur
        return "", sent

    def _media_url(self, name: str) -> str:
        base = (getattr(self.cfg, "public_base", "") or "").strip().rstrip("/")
        return f"{base}/v1/media/{name}" if base else f"/v1/media/{name}"

    def _collect_chat_images_state(self, base_bubble_count: int = 0,
                                   exclude_srcs: set[str] | None = None) -> tuple[list[dict], bool]:
        """Collect content <img> elements and pending-load state from the current agent reply."""
        if not getattr(self, "page", None):
            return [], False
        try:
            raw = self.page.js(self._CHAT_IMAGES_JS % int(base_bubble_count))
            parsed = json.loads(raw) if raw else {}
        except Exception:  # noqa: BLE001
            return [], False
        if isinstance(parsed, list):
            items, pending = parsed, False
        elif isinstance(parsed, dict):
            items = parsed.get("items") or []
            pending = bool(parsed.get("pending"))
        else:
            return [], False
        skip = exclude_srcs or set()
        out = []
        seen = set()
        for item in items:
            if not isinstance(item, dict):
                continue
            src = (item.get("src") or "").strip()
            if not src or src in skip or src in seen:
                continue
            seen.add(src)
            out.append(item)
        return out, pending

    def _collect_chat_images(self, base_bubble_count: int = 0,
                             exclude_srcs: set[str] | None = None) -> list[dict]:
        """Collect content <img> elements from the current agent reply and chat attachments."""
        items, _ = self._collect_chat_images_state(base_bubble_count, exclude_srcs=exclude_srcs)
        return items

    def _save_chat_image_bytes(self, data: bytes, mime: str, src: str) -> str | None:
        if not data or len(data) < 256:
            return None
        media_dir = getattr(self.cfg, "media_dir", None)
        if not media_dir:
            return None
        clean_mime = (mime or "").split(";", 1)[0].strip().lower()
        clean_mime = _MIME_ALIASES.get(clean_mime, clean_mime)
        if not clean_mime or clean_mime in _GENERIC_MIMES or not clean_mime.startswith("image/"):
            clean_mime = _sniff_mime(data) or ""
        if not clean_mime.startswith("image/") or clean_mime == "image/svg+xml":
            return None
        ext = self._pick_ext(clean_mime, src, "image")
        os.makedirs(media_dir, exist_ok=True)
        name = f"{uuid.uuid4().hex}{ext}"
        dst = os.path.join(media_dir, name)
        with open(dst, "wb") as f:
            f.write(data)
        return self._media_url(name)

    @staticmethod
    def _is_direct_public_image(url: str) -> bool:
        """Quick check whether an external HTTP(S) image URL is directly downloadable without cookies."""
        if not url.lower().startswith(("http://", "https://")):
            return False
        host = (urllib.parse.urlsplit(url).hostname or "").lower()
        if any(host == d or host.endswith("." + d) for d in ("muse.ai", "meta.ai", "fbcdn.net")):
            return False
        try:
            req = urllib.request.Request(
                url,
                headers={"User-Agent": "Mozilla/5.0", "Range": "bytes=0-1023"},
            )
            with urllib.request.urlopen(req, timeout=8) as resp:
                if getattr(resp, "status", 200) not in (200, 206):
                    return False
                ctype = (resp.headers.get("Content-Type") or "").split(";", 1)[0].strip().lower()
                if ctype.startswith("image/") and ctype != "image/svg+xml":
                    return True
                sample = resp.read(1024)
                sniffed = _sniff_mime(sample) or ""
                return sniffed.startswith("image/") and sniffed != "image/svg+xml"
        except Exception:  # noqa: BLE001
            return False

    def _materialize_chat_image(self, item: dict) -> str | None:
        """Return a publicly downloadable image URL (hosting blob:/data:/cookie-gated images in media_dir)."""
        src = (item.get("src") or "").strip()
        if not src:
            return None

        # 1. data: URL -> decode directly in Python
        if src.startswith("data:"):
            head, sep, payload = src.partition(",")
            if not sep:
                return None
            mime = head[5:].split(";", 1)[0]
            try:
                data = (base64.b64decode(payload.strip())
                        if ";base64" in head.lower()
                        else urllib.parse.unquote_to_bytes(payload))
            except Exception:  # noqa: BLE001
                return None
            return self._save_chat_image_bytes(data, mime, src)

        # 2. External public HTTP(S) image that is directly reachable without browser cookies
        if src.lower().startswith(("http://", "https://")) and self._is_direct_public_image(src):
            return src

        # 3. blob:, internal Meta Muse URL, or hotlink/cookie-protected URL -> fetch via browser CDP
        target_src = src
        opened_viewer = False
        try:
            if item.get("att_tid") and max(int(item.get("w") or 0), int(item.get("h") or 0)) < 1000:
                full = self._full_image_src({"src": src, "w": item.get("w", 0), "h": item.get("h", 0)}, timeout=10.0)
                if full and full.get("src"):
                    target_src = full["src"]
                    opened_viewer = True
            try:
                data, mime, url = self.extract_bytes(target_src, expect="image", retries=2)
                saved = self._save_chat_image_bytes(data, mime, url or target_src)
                if saved:
                    return saved
            except Exception as exc:  # noqa: BLE001
                log.warning("聊天图片浏览器提取失败 (%s): %s", target_src[:80], exc)
                if target_src != src:
                    try:
                        data, mime, url = self.extract_bytes(src, expect="image", retries=1)
                        saved = self._save_chat_image_bytes(data, mime, url or src)
                        if saved:
                            return saved
                    except Exception:  # noqa: BLE001
                        pass
        finally:
            if opened_viewer:
                self._close_viewer()

        # 4. Last-resort direct fetch with Referer for HTTP(S) URLs blocked by browser CORS
        if src.lower().startswith(("http://", "https://")):
            try:
                req = urllib.request.Request(
                    src,
                    headers={"User-Agent": "Mozilla/5.0", "Referer": "https://muse.ai/"},
                )
                with urllib.request.urlopen(req, timeout=12) as resp:
                    data = resp.read(20 * 1024 * 1024)
                    ctype = resp.headers.get("Content-Type") or ""
                saved = self._save_chat_image_bytes(data, ctype, src)
                if saved:
                    return saved
            except Exception:  # noqa: BLE001
                pass
        return None

    def _emit_chat_images(self, base_bubble_count: int, base_img_srcs: set[str],
                          emitted_text: str):
        items, pending = self._collect_chat_images_state(base_bubble_count, exclude_srcs=base_img_srcs)
        if not items and getattr(self, "page", None):
            # Attachment widgets or late-loading images may mount right after text streaming finishes.
            wait_until = time.time() + (6.0 if pending else 1.2)
            while time.time() < wait_until:
                time.sleep(0.3)
                items, pending = self._collect_chat_images_state(base_bubble_count, exclude_srcs=base_img_srcs)
                if items and not pending:
                    break
                if pending:
                    wait_until = max(wait_until, min(time.time() + 4.0, wait_until + 0.5))
        elif pending and getattr(self, "page", None):
            wait_until = time.time() + 5.0
            while pending and time.time() < wait_until:
                time.sleep(0.3)
                items, pending = self._collect_chat_images_state(base_bubble_count, exclude_srcs=base_img_srcs)
        if not items:
            return
        log.info("【对话图片】捕获到 %d 张候选图片", len(items))
        emitted_urls: set[str] = set()
        has_output = bool(emitted_text.strip())
        for item in items[:8]:
            src = (item.get("src") or "").strip()
            if not src or src in emitted_text:
                continue
            final_url = self._materialize_chat_image(item)
            if not final_url or final_url in emitted_text or final_url in emitted_urls:
                continue
            emitted_urls.add(final_url)
            alt = (item.get("alt") or "image").replace("[", " ").replace("]", " ").strip() or "image"
            prefix = "\n\n" if has_output else ""
            has_output = True
            yield f"{prefix}![{alt}]({final_url})"

    def _chat_stream_turn(self, prompt: str, timeout: int, stop_event, approval_sink=None):
        base_agent, base_text, _ = self._poll_chat()
        base_img_srcs = {
            item["src"] for item in self._collect_chat_images(0) if item.get("src")
        }
        base_approval_ids: set[str] = set()
        if approval_sink is not None:
            try:
                base_approval_ids = {
                    a["approval_id"]
                    for a in self._list_pending_approvals_on_current_page(timeout=5.0)
                    if a.get("approval_id")
                }
            except Exception:
                base_approval_ids = set()

        self._send(prompt)

        t_sent = time.time()
        t_sent_ms = int(t_sent * 1000)
        deadline = t_sent + timeout
        first_token_deadline = min(deadline, t_sent + 40.0)
        sent, last, stable = "", None, 0
        last_cnt = base_agent
        got_first = False
        last_approval_poll = t_sent

        def _check_new_approvals() -> list[dict]:
            if approval_sink is None:
                return []
            try:
                pending = self._list_pending_approvals_on_current_page(timeout=5.0)
            except Exception:
                return []
            if not pending:
                return []
            cur_tid = self._current_thread_id()
            triggered = False
            for item in pending:
                aid = item.get("approval_id") or ""
                if aid and aid not in base_approval_ids:
                    triggered = True
                    break
                if cur_tid and item.get("thread_id") == cur_tid:
                    triggered = True
                    break
                req_ms = item.get("requested_at_ms") or 0
                if isinstance(req_ms, (int, float)) and req_ms >= t_sent_ms - 5000:
                    triggered = True
                    break
            return pending if triggered else []

        # 1. 等待助手生成并开始吐字（高频 60ms 采样，捕获到首批增量文字瞬间 yield 出去）
        while time.time() < first_token_deadline:
            if stop_event is not None and stop_event.is_set():
                return
            time.sleep(0.06)
            cnt, cur, has_stop = self._poll_chat()
            if has_stop:
                # Image generation / web search may keep Stop active longer than 40s before text appears
                first_token_deadline = min(deadline, max(first_token_deadline, time.time() + 15.0))
            if not cur or (cnt <= base_agent and cur == base_text):
                now = time.time()
                if approval_sink is not None and (now - t_sent) >= 2.0 and (now - last_approval_poll) >= 2.5:
                    last_approval_poll = now
                    pending = _check_new_approvals()
                    if pending:
                        log.info("检测到待审批任务 (%d 项)，提前结束等待并返回审批列表", len(pending))
                        try:
                            approval_sink(pending)
                        except Exception:
                            pass
                        return
                if not has_stop and now - t_sent > 2.0:
                    if self._collect_chat_images(base_agent, exclude_srcs=base_img_srcs):
                        got_first = True
                        break
                if now - t_sent > 14.0:
                    try:
                        tail = self.page.js("document.body.innerText.slice(-500)") or ""
                    except Exception:
                        tail = ""
                    if "Still sending" in tail or "Connecting..." in tail:
                        raise MuseGenerationError("云端 VM 连接超时 (Still sending)")
                continue

            delta, sent = self._compute_stream_delta(sent, cur, new_bubble=False)
            if delta:
                yield delta
                last = cur
                last_cnt = cnt
                got_first = True
                break

        if not got_first:
            pending = _check_new_approvals()
            if pending:
                log.info("首字超时前检测到待审批任务 (%d 项)，返回审批列表", len(pending))
                try:
                    approval_sink(pending)
                except Exception:
                    pass
                return
            if self._collect_chat_images(base_agent, exclude_srcs=base_img_srcs):
                yield from self._emit_chat_images(base_agent, base_img_srcs, emitted_text=sent)
                return
            raise MuseGenerationError("等待助手首字响应超时")

        # 2. 持续捕获增量文本
        while time.time() < deadline:
            if stop_event is not None and stop_event.is_set():
                return
            time.sleep(0.06)
            cnt, cur, has_stop = self._poll_chat()
            if not cur:
                if not has_stop:
                    stable += 1
                    if stable >= 10:
                        yield from self._emit_chat_images(base_agent, base_img_srcs, emitted_text=sent)
                        return
                continue

            if cur != last or cnt > last_cnt:
                new_bubble = cnt > last_cnt
                delta, sent = self._compute_stream_delta(sent, cur, new_bubble=new_bubble)
                if delta:
                    yield delta
                last, last_cnt, stable = cur, cnt, 0
            else:
                stable += 1
                # Stop 按钮消失说明前端生成结束；放宽至连续 10 次（约 0.6s）消抖，避免多气泡切换瞬间误断流 (#85)
                if not has_stop and stable >= 10:
                    pending = _check_new_approvals()
                    if pending:
                        try:
                            approval_sink(pending)
                        except Exception:
                            pass
                    yield from self._emit_chat_images(base_agent, base_img_srcs, emitted_text=sent)
                    return
                # 如果输出停滞超过 ~4 秒且仍在运行，检查是否触发了外部操作审批弹窗
                if has_stop and approval_sink is not None and stable >= 65:
                    now = time.time()
                    if (now - last_approval_poll) >= 2.5:
                        last_approval_poll = now
                        pending = _check_new_approvals()
                        if pending:
                            log.info("流式输出期间检测到待审批任务 (%d 项)，提前返回审批列表", len(pending))
                            try:
                                approval_sink(pending)
                            except Exception:
                                pass
                            yield from self._emit_chat_images(base_agent, base_img_srcs, emitted_text=sent)
                            return
                # Stop 按钮仍在时助手可能处于后台检索/多阶段思考，允许等待至 stable >= 1500（约 90s，总时长仍受 deadline 约束）(#85)
                if has_stop and stable >= 1500:
                    yield from self._emit_chat_images(base_agent, base_img_srcs, emitted_text=sent)
                    return

        raise MuseGenerationError("等待助手回复超时")

    def chat(self, cookies: dict, prompt: str, expires: dict | None = None,
             timeout: int | None = None, account_id: str | None = None) -> str:
        """发一条消息，返回完整回复文本（非流式）。"""
        out = ""
        for chunk in self.chat_stream(cookies, prompt, expires, timeout, account_id=account_id):
            out += chunk
        return out

    def extract_bytes(self, src: str, expect: str = "image", retries: int = 4):
        last = "未知"
        for _ in range(retries):
            raw = self.page.js(self._EXTRACT_JS % (json.dumps(src), json.dumps(expect)),
                               await_promise=True, timeout=600)
            try:
                info = json.loads(raw) if isinstance(raw, str) else raw
            except Exception:  # noqa: BLE001
                info = {"ok": False, "err": f"解析失败 {str(raw)[:150]}"}
            if info.get("ok"):
                return base64.b64decode(info["b64"]), info.get("mime", ""), info.get("url", "")
            last = info.get("err", "未知")
            time.sleep(2)
        raise MuseGenerationError(f"未能取回生成结果: {last}")

    # ---------------- 原图（#62）----------------
    # muse.ai 2026-11-19 起聊天气泡里只画一张约 498px 宽的缩略图（blob:，usage=thumbnail），
    # 原图要等用户点开图片查看器时才经网关取回。图片任务在这里点开查看器、取更大的那张，再关掉。
    # 只对看起来是缩略图的结果做（长边 < 1000）；查看器打不开或没有更大的图就退回缩略图并记日志。
    _OPEN_VIEWER_JS = r"""(function(src){
      var img=[...document.querySelectorAll('img')].find(function(m){return (m.currentSrc||m.src||'')===src;});
      if(!img) return 'no-thumbnail';
      var box=img.closest('[data-testid^="hatch-chat-attachment-presentation-"]');
      var b=img.closest('button,[role=button]');
      if(!b||!box||!box.contains(b)) return 'no-button';
      if(b.disabled||b.getAttribute('aria-disabled')==='true') return 'disabled';
      b.click(); return 'clicked';
    })(%s)"""
    _VIEWER_IMG_JS = r"""(function(src, minW){
      var best=null;
      document.querySelectorAll('img').forEach(function(m){
        var s=m.currentSrc||m.src||'';
        if(!s||s===src||!m.complete||!(m.naturalWidth>minW)) return;
        if(m.closest('[data-testid^="hatch-chat-attachment-presentation-"]')) return;
        var area=m.naturalWidth*m.naturalHeight;
        if(!best||area>best.area) best={src:s,w:m.naturalWidth,h:m.naturalHeight,area:area,
          dialog:!!m.closest('[role=dialog],[aria-modal=true]')};
      });
      return JSON.stringify(best);
    })(%s, %s)"""
    _CLOSE_VIEWER_JS = (
        "(function(){var t=document.activeElement||document.body;"
        "['keydown','keyup'].forEach(function(k){t.dispatchEvent(new KeyboardEvent(k,"
        "{key:'Escape',code:'Escape',keyCode:27,which:27,bubbles:true,cancelable:true}));});return 1;})()"
    )

    def _full_image_src(self, att: dict, timeout: float = 20.0) -> dict | None:
        """{src, w, h} of the full-size picture behind a chat thumbnail, or None (keep the thumbnail)."""
        src = att.get("src") or ""
        w, h = int(att.get("w") or 0), int(att.get("h") or 0)
        if not src or not w or max(w, h) >= 1000:
            return None
        try:
            opened = self.page.js(self._OPEN_VIEWER_JS % json.dumps(src))
        except Exception as exc:  # noqa: BLE001
            opened = "error: %s" % type(exc).__name__
        if opened != "clicked":
            log.warning("图片只有 %sx%s 缩略图，没能打开查看器取原图（%s），先返回缩略图", w, h, opened)
            return None
        best, stable = None, 0
        deadline = time.time() + timeout
        while time.time() < deadline:
            time.sleep(0.5)
            try:
                raw = self.page.js(self._VIEWER_IMG_JS % (json.dumps(src), w))
                cur = json.loads(raw) if raw else None
            except Exception:  # noqa: BLE001
                cur = None
            if not cur:
                continue
            if best and cur["src"] == best["src"]:
                stable += 1
            else:
                best, stable = cur, 0
            if stable >= 2:     # the same larger picture for about a second: fully loaded
                break
        if not best:
            log.warning("查看器里没有出现比 %sx%s 更大的图片，先返回缩略图", w, h)
        return best

    _CLOSE_VIEWER_BTN_JS = (
        "(function(){var d=document.querySelector('[role=dialog],[aria-modal=true]');"
        "if(!d)return 'none';"
        "var b=d.querySelector('button[aria-label=\"Close\" i],button[aria-label*=\"close\" i],"
        "button[aria-label*=\"关闭\"]');"
        "if(!b)return 'no-button';b.click();return 'clicked';})()"
    )
    _DIALOG_OPEN_JS = "!!document.querySelector('[role=dialog],[aria-modal=true]')"

    def _close_viewer(self):
        """关掉媒体查看器。

        视频查看器（data-hatch-media-lightbox）只认真实按键：JS 合成的 Escape 对它无效，
        所以先点对话框里的 Close，没关掉再补一次真实 Escape 键，最后才退回旧的合成事件。
        """
        if not self.page:
            return
        try:
            state = self.page.js(self._CLOSE_VIEWER_BTN_JS)
        except Exception:  # noqa: BLE001
            state = "error"
        if state == "none":
            return
        for attempt in ("button", "key"):
            if attempt == "key":
                try:
                    for kind in ("keyDown", "keyUp"):
                        self.page.send("Input.dispatchKeyEvent",
                                       {"type": kind, "key": "Escape", "code": "Escape",
                                        "windowsVirtualKeyCode": 27, "nativeVirtualKeyCode": 27})
                except Exception:  # noqa: BLE001
                    pass
            deadline = time.time() + 2.0
            while time.time() < deadline:
                try:
                    if not self.page.js(self._DIALOG_OPEN_JS):
                        return
                except Exception:  # noqa: BLE001
                    return
                time.sleep(0.2)
        try:
            self.page.js(self._CLOSE_VIEWER_JS)
        except Exception:  # noqa: BLE001
            pass

    # ---------------- 下载兜底 ----------------
    def _download_fallback(self, src: str, timeout: int = 180) -> str | None:
        directory = self.download_dir
        before = set(os.listdir(directory))
        # ponytail: fail closed when the selected result has no local download;
        # never click an unrelated/global button that can return the upload.
        clicked = self.page.js("""(function(src){
            var media=[...document.querySelectorAll('img,video')]
                .find(m=>(m.currentSrc||m.src||'')===src);
            var node=media && media.closest('[data-testid^="hatch-chat-attachment-presentation-"]');
            if(!node) return 'none';
            node=node.closest('[class*="group/widget-presentation"]')||node;
            var b=[...node.querySelectorAll('button,[role=button]')]
                .find(x=>/下载|保存|download/i.test(x.getAttribute('aria-label')||''));
            if(!b) return 'none';
            b.click();return 'ok';
        })(%s)""" % json.dumps(src))
        if clicked == "none":
            return None
        deadline = time.time() + timeout
        while time.time() < deadline:
            time.sleep(1.5)
            new = [f for f in (set(os.listdir(directory)) - before)
                   if not f.endswith(".crdownload")]
            if new:
                p = os.path.join(directory, max(
                    new, key=lambda f: os.path.getmtime(os.path.join(directory, f))))
                if os.path.getsize(p) > 0:
                    return p
        return None

    def _normalize_image(self, img: str) -> tuple[str, str]:
        """Normalize one reference file (image/video/audio/document) and enforce
        source, MIME, size and video-duration policy."""
        if not img:
            return "", "image/png"
        img = str(img).strip()

        def checked(data: bytes, mime: str, fallback: str = "image/png",
                    name: str = "") -> tuple[str, str]:
            mime = (mime or "").split(";", 1)[0].strip().lower()
            mime = _MIME_ALIASES.get(mime, mime)
            if mime in _GENERIC_MIMES:
                mime = (_sniff_mime(data)
                        or _MIME_ALIASES.get(mimetypes.guess_type(name)[0] or "",
                                             mimetypes.guess_type(name)[0] or "")
                        or "")
            if mime not in REFERENCE_MIME_EXT:
                raise MuseGenerationError(
                    f"参考文件类型不受支持（{mime or 'unknown'}）；"
                    "支持图片、视频(mp4/mov/webm/3gp)、音频(mp3/wav/m4a/ogg/flac/aac/opus)与 PDF/Word")
            if len(data) > MAX_REFERENCE_IMAGE_BYTES:
                raise MuseGenerationError(
                    f"单个参考素材超过 {MAX_REFERENCE_IMAGE_BYTES // _MIB} MiB 限制")
            if mime.startswith("video/"):
                seconds = _webm_duration(data) if mime == "video/webm" else _mp4_duration(data)
                if seconds is None or not math.isfinite(seconds) or seconds <= 0:
                    raise MuseGenerationError("无法确认参考视频时长，请提供带有效时长信息的 MP4/MOV/WebM/3GP 文件")
                if seconds > MAX_REFERENCE_VIDEO_SECONDS:
                    raise MuseGenerationError(
                        f"参考视频时长 {seconds:.0f} 秒，超过 {MAX_REFERENCE_VIDEO_SECONDS} 秒限制")
            return base64.b64encode(data).decode("ascii"), mime

        if img.startswith("data:"):
            head, sep, payload = img.partition(",")
            if not sep:
                raise MuseGenerationError("参考图 Data URL 格式无效")
            mime = head[5:].split(";", 1)[0]
            try:
                data = (base64.b64decode(payload.strip(), validate=True)
                        if ";base64" in head.lower()
                        else urllib.parse.unquote_to_bytes(payload))
            except (binascii.Error, ValueError) as exc:
                raise MuseGenerationError("参考图 Data URL 编码无效") from exc
            return checked(data, mime)

        if img.startswith(("http://", "https://")):
            try:
                req = urllib.request.Request(img, headers={"User-Agent": "Mozilla/5.0"})
                response = (urllib.request.urlopen(req, timeout=20)
                            if self.cfg.ref_image_private_fetch
                            else _open_public_ref_image(img))
                with response as resp:
                    declared = resp.headers.get("Content-Type")
                    mime = resp.headers.get_content_type() if declared else ""
                    data = resp.read(MAX_REFERENCE_IMAGE_BYTES + 1)
                return checked(data, mime, name=urllib.parse.urlsplit(img).path)
            except (RefImageSafetyError, MuseGenerationError):
                raise
            except Exception as exc:
                raise MuseGenerationError(
                    f"下载远程参考图失败: {type(exc).__name__}") from exc

        # Raw Base64 contains no server-side path and remains safe in restricted mode.
        try:
            return checked(base64.b64decode(img, validate=True), "")
        except (binascii.Error, ValueError):
            pass

        if not self.cfg.ref_image_local_files:
            raise RefImageSafetyError(
                "参考图本地路径被拒绝；如确需读取服务器文件，请显式设置 "
                "MUSE2API_REF_IMAGE_LOCAL_FILES=1")
        if os.path.isfile(img):
            try:
                if os.path.getsize(img) > MAX_REFERENCE_IMAGE_BYTES:
                    raise MuseGenerationError(
                        f"单个参考素材超过 {MAX_REFERENCE_IMAGE_BYTES // _MIB} MiB 限制")
                with open(img, "rb") as f:
                    return checked(f.read(MAX_REFERENCE_IMAGE_BYTES + 1),
                                   mimetypes.guess_type(img)[0] or "", name=img)
            except MuseGenerationError:
                raise
            except Exception as exc:
                raise MuseGenerationError(
                    f"读取本地参考图失败: {type(exc).__name__}") from exc
        raise MuseGenerationError("参考图必须是 URL、Data URL、本地图片或有效 Base64")

    def _clear_attachments(self):
        """清除聊天输入框里遗留的附件缩略图（兼容中/英文 UI）。"""
        try:
            self.page.js(
                "(function(){"
                "var btns=Array.from(document.querySelectorAll('button[aria-label]')).filter(function(b){"
                "var al=b.getAttribute('aria-label')||'';"
                "return /remove\\s*attachment|移除附件|删除附件|移除|删除/i.test(al);"
                "});"
                "btns.forEach(function(b){b.click();});"
                "Array.from(document.querySelectorAll('input[type=\"file\"]')).forEach(function(inp){inp.value='';});"
                "return btns.length;"
                "})()")
            time.sleep(0.3)
        except Exception:
            pass

    # 新版 muse 页面已没有 hatch-composer-placeholder-overlay，也不包 <form>：
    # 输入框所在容器是 textarea 往上第二层，附件的「Remove attachment」按钮在那里。
    # 旧结构（overlay / form）优先，新结构从 textarea 逐级向上找最近的一层。
    _COMPOSER_ROOTS_JS = """
        function __composerRoots(){
            var ov = document.querySelector('[data-testid="hatch-composer-placeholder-overlay"]');
            var legacy = ov ? (ov.closest('form') || ov.parentElement.parentElement.parentElement) : null;
            if (legacy) return [legacy];
            var ta = document.querySelector('textarea');
            if (!ta) return [];
            var form = ta.closest('form');
            if (form) return [form];
            var out = [], el = ta.parentElement;
            for (var i = 0; i < 4 && el && el !== document.body; i++) { out.push(el); el = el.parentElement; }
            return out;
        }
    """

    _FILE_INPUT_JS = "(function(){" + _COMPOSER_ROOTS_JS + """
        var inputs = Array.from(document.querySelectorAll('input[type="file"]'));
        var roots = __composerRoots();
        for (var r of roots) {
            var hit = inputs.find(function(x){ return r.contains(x); });
            if (hit) return hit;
        }
        return null;
    })()"""

    _ATTACHED_COUNT_JS = "(function(){" + _COMPOSER_ROOTS_JS + """
        var rx = /remove\\s*attachment|移除附件|删除附件/i;
        var bubble = '[class*=chat-user-bubble], [class*="group/msg"], [class*=hatch-chat-groupable-bubble]';
        var roots = __composerRoots();
        for (var r of roots) {
            var n = Array.from(r.querySelectorAll('button[aria-label]')).filter(function(b){
                return rx.test(b.getAttribute('aria-label') || '') && !b.closest(bubble);
            }).length;
            if (n) return n;
        }
        return 0;
    })()"""

    def _set_input_files(self, paths: list[str]):
        """用 CDP 直接把磁盘文件交给上传控件（大视频不再经 base64 注入页面）。"""
        res = self.page.send("Runtime.evaluate", {
            "expression": self._FILE_INPUT_JS, "returnByValue": False})
        object_id = (res.get("result", {}).get("result", {}) or {}).get("objectId")
        if not object_id:
            raise MuseGenerationError("找不到上传控件，已停止生成")
        self.page.send("DOM.setFileInputFiles",
                       {"files": paths, "objectId": object_id}, timeout=60)

    def _attach_images(self, image_data: list[str]) -> dict | None:
        """逐个附加参考素材（图片/视频/音频/文档），并确认全部进入输入框。

        返回 {"dir": 临时目录, "hashes": 素材 sha256 集合}；调用方在生成结束后
        删除临时目录（Chromium 在发送时才读取文件内容），并用 hashes 防止把
        刚上传的素材当成生成结果交付。
        """
        if len(image_data) > MAX_REFERENCE_IMAGES:
            raise MuseGenerationError(f"参考素材最多 {MAX_REFERENCE_IMAGES} 个")
        files = []
        total_bytes = 0
        for index, value in enumerate(image_data):
            if not value:
                continue
            b64, mime = self._normalize_image(value)
            if not b64:
                raise MuseGenerationError(f"第 {index + 1} 个参考素材读取失败，已停止生成")
            try:
                data = base64.b64decode(b64, validate=True)
            except (binascii.Error, ValueError) as exc:
                raise MuseGenerationError(f"第 {index + 1} 个参考素材编码无效") from exc
            total_bytes += len(data)
            if total_bytes > MAX_REFERENCE_TOTAL_BYTES:
                raise MuseGenerationError(
                    f"参考素材总大小超过 {MAX_REFERENCE_TOTAL_BYTES // _MIB} MiB 限制")
            files.append((index + 1, data, mime))
        if not files:
            return None

        self._clear_attachments()
        # Snap Chromium cannot read the host's /tmp; profile_dir is shared with it.
        os.makedirs(self.cfg.profile_dir, exist_ok=True)
        upload_dir = tempfile.mkdtemp(prefix="muse2api-refs-", dir=self.cfg.profile_dir)
        hashes = set()
        file_paths = []
        try:
            for index, data, mime in files:
                path = os.path.join(
                    upload_dir, f"reference_{index}{REFERENCE_MIME_EXT.get(mime, '.bin')}")
                with open(path, "wb") as f:
                    f.write(data)
                hashes.add(hashlib.sha256(data).hexdigest())
                file_paths.append(path)
        except Exception as e:
            shutil.rmtree(upload_dir, ignore_errors=True)
            raise MuseGenerationError("附加参考素材失败，已停止生成") from e

        try:
            # A remove button proves attachment presence, not upstream processing success.
            # Wait for each file to mount before feeding the next one so rapid consecutive
            # DOM.setFileInputFiles calls do not overwrite React's in-flight upload state.
            deadline = time.monotonic() + max(30.0, 15.0 * len(file_paths))
            attached_count = 0
            for expected, path in enumerate(file_paths, 1):
                try:
                    self._set_input_files([path])
                except MuseGenerationError:
                    raise
                except Exception as e:
                    raise MuseGenerationError("附加参考素材失败，已停止生成") from e
                retry_at = time.monotonic() + 8.0
                retried = False
                while time.monotonic() < deadline:
                    attached_count = int(self.page.js(self._ATTACHED_COUNT_JS) or 0)
                    if attached_count >= expected:
                        break
                    if not retried and time.monotonic() >= retry_at:
                        retried = True
                        try:
                            self._set_input_files([path])
                        except MuseGenerationError:
                            raise
                        except Exception as e:
                            raise MuseGenerationError("附加参考素材失败，已停止生成") from e
                    time.sleep(0.3)
                else:
                    raise MuseGenerationError(
                        f"参考素材上传未确认（{attached_count}/{len(file_paths)}），已停止生成")
                if expected < len(file_paths):
                    time.sleep(0.25)
            time.sleep(0.5)
            return {"dir": upload_dir, "hashes": hashes}
        except Exception:
            shutil.rmtree(upload_dir, ignore_errors=True)
            raise

    def _attach_image(self, image_data: str):
        """Backward-compatible single-reference wrapper."""
        self._attach_images([image_data])
    # ---------------- 主流程 ----------------
    def generate(self, cookies: dict, prompt: str, expect: str = "image",
                 timeout: int = 240, expires: dict | None = None, account_id: str | None = None,
                 on_progress=None, reference_image: str | None = None,
                 reference_images: list[str] | None = None,
                 stop_event=None) -> dict:
        deadline = time.monotonic() + timeout
        self.ensure_page(cookies, expires, account_id=account_id)
        self.reset_thread(for_chat=False)
        self._scroll_bottom()
        refs = list(reference_images or ([] if not reference_image else [reference_image]))
        upload = self._attach_images(refs) if refs else None
        if not refs:
            self._clear_attachments()
        try:
            return self._generate_attached(prompt, expect, deadline, on_progress,
                                           stop_event, (upload or {}).get("hashes") or set())
        finally:
            if upload:
                shutil.rmtree(upload["dir"], ignore_errors=True)

    def _generate_attached(self, prompt: str, expect: str, deadline: float,
                           on_progress, stop_event, upload_hashes: set) -> dict:
        atts_before = self.attachments()
        baseline_sources = {a.get(k) for a in atts_before for k in ("src", "vSrc", "iSrc") if a.get(k)}
        base = atts_before[-1] if atts_before else {}
        baseline_src = base.get("src") or ""
        base_agent_cnt = self._agent_count()
        if time.monotonic() >= deadline:
            raise MuseGenerationError("任务准备超时，已停止发送")
        if self._send(prompt) not in ("clicked", "enter-sent"):
            raise MuseGenerationError("提示词发送未确认，已停止生成")
        os.makedirs(self.cfg.media_dir, exist_ok=True)
        # 页面若把刚上传的素材渲染成"结果"，按哈希识别出来并继续等待真正的成品
        while time.monotonic() < deadline:
            if stop_event is not None and stop_event.is_set():
                raise MuseGenerationError("任务已取消")
            att = self._wait_attachment(
                baseline_src, max(0, deadline - time.monotonic()), expect, on_progress=on_progress,
                base_agent_cnt=base_agent_cnt, base_att_cnt=len(atts_before),
                stop_event=stop_event, baseline_sources=baseline_sources
            )
            if not att:
                self._debug_dump("no-attachment")
                raise MuseGenerationError("等待生成超时，未出现新的生成结果")

            try:
                data = mime = url = None
                selected_src = (att.get("vSrc") if expect == "video" else None) or att.get("src") or ""
                out_w, out_h = att.get("w"), att.get("h")
                full = self._full_image_src(att) if expect == "image" else None
                if full:
                    try:
                        data, mime, url = self.extract_bytes(full["src"], expect=expect)
                        out_w, out_h = full["w"], full["h"]
                        log.info("取到原图 %sx%s（聊天里的缩略图 %sx%s）", full["w"], full["h"], att.get("w"), att.get("h"))
                    except Exception:  # noqa: BLE001
                        data = mime = url = None
                        log.warning("原图读取失败，改用缩略图")
                    self._close_viewer()
                try:
                    if not data:
                        data, mime, url = self.extract_bytes(selected_src, expect=expect)
                except Exception:  # noqa: BLE001
                    self._debug_dump("extract-fail")

                if data and hashlib.sha256(data).hexdigest() in upload_hashes:
                    log.warning("命中的附件是本次上传的参考素材，忽略并继续等待: %s", selected_src[:80])
                    baseline_sources |= {att.get(k) for k in ("src", "vSrc", "iSrc") if att.get(k)}
                    time.sleep(0.1)
                    continue

                if data:
                    ext = self._pick_ext(mime, url, expect)
                    name = f"{uuid.uuid4().hex}{ext}"
                    dst = os.path.join(self.cfg.media_dir, name)
                    with open(dst, "wb") as f:
                        f.write(data)
                    kind = "video" if ext in (".mp4", ".webm", ".mov") else "image"
                    if expect == "video" and kind != "video":
                        raise MuseGenerationError(f"期望生成视频，但提取成品类型为图片 ({ext})，拒绝以图片冒充视频交付")
                    return {"path": dst, "filename": name, "size": len(data), "ext": ext, "mime": mime,
                            "kind": kind,
                            "via": "blob", "attachment": att.get("tid"),
                            "w": out_w, "h": out_h}

                path = self._download_fallback(selected_src)
                if not path:
                    raise MuseGenerationError("已生成但未能取回文件")
                with open(path, "rb") as f:
                    digest = hashlib.sha256(f.read()).hexdigest()
                if digest in upload_hashes:
                    os.remove(path)
                    log.warning("下载到的文件是本次上传的参考素材，忽略并继续等待")
                    baseline_sources |= {att.get(k) for k in ("src", "vSrc", "iSrc") if att.get(k)}
                    time.sleep(0.1)
                    continue
                ext = os.path.splitext(path)[1].lower() or ".bin"
                name = f"{uuid.uuid4().hex}{ext}"
                dst = os.path.join(self.cfg.media_dir, name)
                shutil.move(path, dst)
                kind = "video" if ext in (".mp4", ".webm", ".mov") else "image"
                if expect == "video" and kind != "video":
                    raise MuseGenerationError(f"期望生成视频，但下载成品类型为图片 ({ext})，拒绝以图片冒充视频交付")
                return {"path": dst, "filename": name, "size": os.path.getsize(dst), "ext": ext, "mime": "",
                        "kind": kind,
                        "via": "download", "attachment": att.get("tid"),
                        "w": att.get("w"), "h": att.get("h")}
            finally:
                # 视频结果是从查看器里取的：无论成功失败都关掉查看器，
                # 免得残留对话框里的旧视频被下一个任务当成结果。
                if att.get("viewer"):
                    self._close_viewer()
        raise MuseGenerationError("页面只返回了本次上传的参考素材，未出现新的生成结果")

    @staticmethod
    def _pick_ext(mime: str, url: str, expect: str) -> str:
        m = (mime or "").lower()
        for key, ext in (("mp4", ".mp4"), ("webm", ".webm"), ("png", ".png"),
                         ("jpeg", ".jpg"), ("jpg", ".jpg"), ("webp", ".webp"),
                         ("gif", ".gif")):
            if key in m:
                return ext
        for e in (".mp4", ".webm", ".png", ".jpg", ".webp"):
            if e in (url or "").lower():
                return e
        return ".mp4" if expect == "video" else ".png"

    def _debug_dump(self, tag: str):
        try:
            info = self.page.js(
                "JSON.stringify({atts:[...document.querySelectorAll('" + ATT_SEL + "')]"
                ".map(function(a){var m=a.querySelector('img,video');return {"
                "tid:a.getAttribute('data-testid'),"
                "src:m?(m.currentSrc||m.src||'').slice(0,60):''};}),"
                "buttons:[...document.querySelectorAll('button,[role=button]')]"
                ".filter(b=>b.offsetParent!==null)"
                ".map(b=>b.getAttribute('aria-label')||b.innerText.trim().slice(0,20))"
                ".filter(Boolean).slice(-40),"
                "agentHtml:(()=>{var bs=[...document.querySelectorAll('div[class*=\"hatch-chat-groupable-bubble\"]')]"
                ".filter(b=>/hatch-agent-bubble-bg/.test(b.className||''));"
                "return bs.length?(bs[bs.length-1].outerHTML||'').slice(0,6000):'';})(),"
                "dialogs:[...document.querySelectorAll('[role=dialog],[aria-modal=true]')].length,"
                "tail:document.body.innerText.slice(-500)})")
            with open(os.path.join(self.cfg.data_dir, f"debug-{tag}.json"), "w",
                      encoding="utf-8") as f:
                f.write(str(info))
        except Exception:  # noqa: BLE001
            pass
