#!/usr/bin/env python3
"""Hosted-Windows-only *visual* first-chat verifier for bot-workspace.

Independent optional route for the installed-app journey when accessibility
trees are unusable (the frozen 683e364948 hosted UIA run could not identify
the local-OMP radio).  It attaches to an **already launched** native window:
it never launches, mutates, or simulates the application.

Observed evidence
-----------------
* exact identity: PID -> image path equals --exe, exactly one visible top-level
  HWND owned by that PID, non-iconic, usable client rect, and the HWND must be
  (or become) the real foreground before every input and every pixel read;
* real screenshots: BitBlt from the screen DC into a DIB limited to the window
  client rectangle, decoded to RGB, read by ``rapidocr`` 3.10.0
  (``from rapidocr import RapidOCR``; output is ``RapidOCROutput`` with
  ``.boxes``/``.txts``/``.scores``; PNG bytes are accepted directly).
  The pinned wheel's bundled PP-OCRv6 det/rec and cls models are checked
  read-only; no path override or runtime model fetch is used;
* render-independent selectors from model_settings.dart / composer.dart:
  连接你的第一个模型, 使用本机 OMP 配置, 模型服务提供方, 模型名称,
  我已了解并同意上述数据边界, 保存配置, 主管, 发消息… (or a unique
  geometry-detected composer field), 发送 (tooltip corroborated on hover).
  If a selector is below the viewport, the page is scrolled with real mouse
  wheel input; clicks always use the observed box of the frame it came from;
* navigation only through OS UI input (SendInput keystrokes, mouse clicks and
  wheel).  No UIA/MSAA ValuePattern, no WM_SETTEXT, no screen scripting, no
  writes to application state, credentials, registry or the app-data tree;
  no synthetic Alt or other input to an unrelated foreground window.

Postconditions
--------------
1. read-only ``<data>/model.json`` has exact ``provider`` (app lowercases it),
   ``model`` and ``authSource == "localOmp"``;
2. the root bot record key ``supervisor`` exists, and 主管 is visible with a
   composer before any send;
3. the prompt names the marker in two pieces, so the contiguous marker cannot
   occur in the instruction, echoed bubble, or pre-send baseline;
4. after sending with plain Enter, a *new* OCR box containing the contiguous
   marker is seen above the composer row, and a persisted ``kind='message'``
   record on the same ``supervisor`` bot has ``author='bot'``,
   ``status='complete'`` and ``text`` exactly equal to the marker, with seq
   after the pre-send baseline and the synthetic user prompt.  Both must hold;
   the store is polled inside the reply loop, never inferred from a tooltip.

Prerequisites / evidence limits
-------------------------------
* GitHub-hosted Windows x64 disposable runner (GITHUB_ACTIONS=true,
  RUNNER_ENVIRONMENT=github-hosted, PROCESSOR_ARCHITECTURE=AMD64, RUNNER_TEMP),
  absolute isolated --data below RUNNER_TEMP with no pre-existing model.json.
* Python 3.12 with ``rapidocr==3.10.0`` and ``onnxruntime==1.32.0`` (numpy is
  included).  OCR confidence is glyph recognition, not a semantic guarantee.
* If no Chinese text is recognized before the first input, the reason is
  FOREGROUND_CAPTURE_BLANK (uniform capture) or PAGE_TEXT_UNRECOGNIZED
  (nonblank page), and no input is attempted.
* Only a small fixed synthetic-only ROI crop is written, and only when
  --image is supplied.  Full client frames stay in memory; the receipt and
  stdout contain counts, never OCR text or message bodies.

Exit codes (mirrors tool/qa/windows_local_model.py)
---------------------------------------------------
  0  ok    - every required postcondition observed
  1  skip  - blocked: environment, identity/foreground guard, pinned OCR,
             blank/unrecognized page, ambiguity or unobservable step
  2  fail  - observed product contradiction: config mismatch, root key or
             settings/reply postcondition false, missing persisted reply

Sources: lib/ui/model_settings.dart (title/auth radio/fields/privacy/save),
lib/ui/composer.dart (hint, Enter send, hover tooltip), lib/main.dart and
lib/core/workspace_controller.dart (model.json, workspace.sqlite3, root bot),
lib/core/workspace_models.dart (ChatMessage author/status/botId/text),
lib/core/workspace_store.dart (workspace_records schema).
"""
from __future__ import annotations

import argparse
import ctypes
import json
import os
import re
import sqlite3
import struct
import sys
import time
import unicodedata
import zlib
from dataclasses import dataclass
from pathlib import Path
from typing import Any

from ctypes import wintypes

from windows_gui_runtime_receipt import WindowsGuiRuntimeReceipt

EXIT_OK = 0
EXIT_SKIP = 1
EXIT_FAIL = 2
SCHEMA = "bot-workspace/windows-visual-first-chat/v1"

MARKER = "QA_WIN_LOCAL_OK"
PROMPT = (
    "Reply with only the token formed by joining QA_WIN_LOCAL and _OK "
    "with no space and no explanation."
)
PROMPT_FRAGMENT = "QA_WIN_LOCAL"

def first_chat_fixture(model: str) -> tuple[str, str, str]:
    if model == "qwen3-0.6b":
        from windows_model_control import GUI_PROMPT, MARKER as CONTROL_MARKER, PROMPT_FRAGMENT as CONTROL_FRAGMENT

        return GUI_PROMPT, CONTROL_FRAGMENT, CONTROL_MARKER
    return PROMPT, PROMPT_FRAGMENT, MARKER


TITLE = "连接你的第一个模型"
LOCAL_OMP = "使用本机 OMP 配置"
PROVIDER_LABEL = "模型服务提供方"
MODEL_LABEL = "模型名称"
PRIVACY_LABEL = "我已了解并同意上述数据边界"
SAVE_LABEL = "保存配置"
SUPERVISOR = "主管"
COMPOSER_HINT = "发消息…"
SEND_LABEL = "发送"

SETTINGS_TIMEOUT_S = 45.0
REPLY_TIMEOUT_S = 180.0
POLL_S = 0.5
MAX_SCROLLS = 8

ROI_W = 360
ROI_H = 140
ROI_BOTTOM_GAP = 84

SRCCOPY = 0x00CC0020
CAPTUREBLT = 0x40000000
DIB_RGB_COLORS = 0
SW_RESTORE = 9
VK_CONTROL = 0x11
VK_RETURN = 0x0D
KEYEVENTF_UNICODE = 0x0004
KEYEVENTF_KEYUP = 0x0002
MOUSEEVENTF_LEFTDOWN = 0x0002
MOUSEEVENTF_LEFTUP = 0x0004
MOUSEEVENTF_WHEEL = 0x0800
PROCESS_QUERY_LIMITED_INFORMATION = 0x1000


class Verdict(Exception):
    def __init__(self, status: str, phase: str, reason: str, **extra: Any) -> None:
        super().__init__(reason)
        self.status, self.phase, self.reason, self.extra = status, phase, reason, extra


def blocked(phase: str, reason: str, **extra: Any) -> None:
    raise Verdict("skip", phase, reason, **extra)


def failed(phase: str, reason: str, **extra: Any) -> None:
    raise Verdict("fail", phase, reason, **extra)


def norm(text: str) -> str:
    value = unicodedata.normalize("NFKC", text or "")
    return "".join(char for char in value if not char.isspace()).casefold()


ULONG_PTR = ctypes.c_ulonglong if ctypes.sizeof(ctypes.c_void_p) == 8 else ctypes.c_ulong


class POINT(ctypes.Structure):
    _fields_ = [("x", wintypes.LONG), ("y", wintypes.LONG)]


class RECT(ctypes.Structure):
    _fields_ = [
        ("left", wintypes.LONG), ("top", wintypes.LONG),
        ("right", wintypes.LONG), ("bottom", wintypes.LONG),
    ]


class MOUSEINPUT(ctypes.Structure):
    _fields_ = [
        ("dx", wintypes.LONG), ("dy", wintypes.LONG),
        ("mouseData", wintypes.DWORD), ("dwFlags", wintypes.DWORD),
        ("time", wintypes.DWORD), ("dwExtraInfo", ULONG_PTR),
    ]


class KEYBDINPUT(ctypes.Structure):
    _fields_ = [
        ("wVk", wintypes.WORD), ("wScan", wintypes.WORD),
        ("dwFlags", wintypes.DWORD), ("time", wintypes.DWORD),
        ("dwExtraInfo", ULONG_PTR),
    ]


class HARDWAREINPUT(ctypes.Structure):
    _fields_ = [("uMsg", wintypes.DWORD), ("wParamL", wintypes.WORD), ("wParamH", wintypes.WORD)]


class INPUTUNION(ctypes.Union):
    _fields_ = [("mi", MOUSEINPUT), ("ki", KEYBDINPUT), ("hi", HARDWAREINPUT)]


class INPUT(ctypes.Structure):
    _anonymous_ = ("u",)
    _fields_ = [("type", wintypes.DWORD), ("u", INPUTUNION)]


class BITMAPINFOHEADER(ctypes.Structure):
    _fields_ = [
        ("biSize", wintypes.DWORD), ("biWidth", wintypes.LONG),
        ("biHeight", wintypes.LONG), ("biPlanes", wintypes.WORD),
        ("biBitCount", wintypes.WORD), ("biCompression", wintypes.DWORD),
        ("biSizeImage", wintypes.DWORD), ("biXPelsPerMeter", wintypes.LONG),
        ("biYPelsPerMeter", wintypes.LONG), ("biClrUsed", wintypes.DWORD),
        ("biClrImportant", wintypes.DWORD),
    ]


class BITMAPINFO(ctypes.Structure):
    _fields_ = [("bmiHeader", BITMAPINFOHEADER), ("bmiColors", wintypes.DWORD * 1)]


class Win32:
    def __init__(self) -> None:
        self.user32 = ctypes.WinDLL("user32", use_last_error=True)
        self.kernel32 = ctypes.WinDLL("kernel32", use_last_error=True)
        self.gdi32 = ctypes.WinDLL("gdi32", use_last_error=True)
        self._bind()

    def _bind(self) -> None:
        u, k, g = self.user32, self.kernel32, self.gdi32
        u.GetForegroundWindow.restype = ctypes.c_void_p
        u.GetWindowThreadProcessId.argtypes = [ctypes.c_void_p, ctypes.POINTER(wintypes.DWORD)]
        u.GetWindowThreadProcessId.restype = wintypes.DWORD
        u.EnumWindows.argtypes = [ctypes.c_void_p, wintypes.LPARAM]
        u.EnumWindows.restype = wintypes.BOOL
        u.IsWindowVisible.argtypes = [ctypes.c_void_p]
        u.IsIconic.argtypes = [ctypes.c_void_p]
        u.GetClientRect.argtypes = [ctypes.c_void_p, ctypes.POINTER(RECT)]
        u.GetWindowTextLengthW.argtypes = [ctypes.c_void_p]
        u.GetWindowTextW.argtypes = [ctypes.c_void_p, wintypes.LPWSTR, ctypes.c_int]
        u.ClientToScreen.argtypes = [ctypes.c_void_p, ctypes.POINTER(POINT)]
        u.ShowWindow.argtypes = [ctypes.c_void_p, ctypes.c_int]
        u.BringWindowToTop.argtypes = [ctypes.c_void_p]
        u.SetForegroundWindow.argtypes = [ctypes.c_void_p]
        u.AttachThreadInput.argtypes = [wintypes.DWORD, wintypes.DWORD, wintypes.BOOL]
        u.GetDC.argtypes = [ctypes.c_void_p]
        u.GetDC.restype = ctypes.c_void_p
        u.ReleaseDC.argtypes = [ctypes.c_void_p, ctypes.c_void_p]
        u.SetCursorPos.argtypes = [ctypes.c_int, ctypes.c_int]
        u.SendInput.argtypes = [wintypes.UINT, ctypes.POINTER(INPUT), ctypes.c_int]
        u.SendInput.restype = wintypes.UINT
        k.OpenProcess.argtypes = [wintypes.DWORD, wintypes.BOOL, wintypes.DWORD]
        k.OpenProcess.restype = ctypes.c_void_p
        k.CloseHandle.argtypes = [ctypes.c_void_p]
        k.QueryFullProcessImageNameW.argtypes = [
            ctypes.c_void_p, wintypes.DWORD, wintypes.LPWSTR, ctypes.POINTER(wintypes.DWORD)
        ]
        k.QueryFullProcessImageNameW.restype = wintypes.BOOL
        k.GetCurrentThreadId.restype = wintypes.DWORD
        g.CreateCompatibleDC.argtypes = [ctypes.c_void_p]
        g.CreateCompatibleDC.restype = ctypes.c_void_p
        g.CreateCompatibleBitmap.argtypes = [ctypes.c_void_p, ctypes.c_int, ctypes.c_int]
        g.CreateCompatibleBitmap.restype = ctypes.c_void_p
        g.SelectObject.argtypes = [ctypes.c_void_p, ctypes.c_void_p]
        g.SelectObject.restype = ctypes.c_void_p
        g.BitBlt.argtypes = [
            ctypes.c_void_p, ctypes.c_int, ctypes.c_int, ctypes.c_int, ctypes.c_int,
            ctypes.c_void_p, ctypes.c_int, ctypes.c_int, wintypes.DWORD,
        ]
        g.BitBlt.restype = wintypes.BOOL
        g.GetDIBits.argtypes = [
            ctypes.c_void_p, ctypes.c_void_p, wintypes.UINT, wintypes.UINT,
            ctypes.c_void_p, ctypes.c_void_p, wintypes.UINT,
        ]
        g.GetDIBits.restype = ctypes.c_int
        g.DeleteObject.argtypes = [ctypes.c_void_p]
        g.DeleteDC.argtypes = [ctypes.c_void_p]


def make_dpi_aware() -> None:
    try:
        ctypes.WinDLL("shcore").SetProcessDpiAwareness(2)
    except Exception:
        try:
            ctypes.WinDLL("user32").SetProcessDPIAware()
        except Exception:
            pass


def png_chunk(tag: bytes, data: bytes) -> bytes:
    return (
        struct.pack(">I", len(data)) + tag + data
        + struct.pack(">I", zlib.crc32(tag + data) & 0xFFFFFFFF)
    )


def encode_png(rgb: bytes, width: int, height: int) -> bytes:
    stride = width * 3
    raw = b"".join(b"\x00" + rgb[y * stride:(y + 1) * stride] for y in range(height))
    header = struct.pack(">IIBBBBB", width, height, 8, 2, 0, 0, 0)
    return (
        b"\x89PNG\r\n\x1a\n" + png_chunk(b"IHDR", header)
        + png_chunk(b"IDAT", zlib.compress(raw, 6)) + png_chunk(b"IEND", b"")
    )


@dataclass
class Frame:
    rgb: Any  # numpy uint8 array (height, width, 3)
    origin: tuple[int, int]  # client origin in screen pixels

    @property
    def width(self) -> int:
        return int(self.rgb.shape[1])

    @property
    def height(self) -> int:
        return int(self.rgb.shape[0])

    def png(self) -> bytes:
        return encode_png(self.rgb.tobytes(), self.width, self.height)

    def crop_png(self, rect: tuple[int, int, int, int]) -> bytes:
        x1, y1, x2, y2 = rect
        crop = self.rgb[y1:y2, x1:x2]
        return encode_png(crop.tobytes(), crop.shape[1], crop.shape[0])

    def screen(self, x: float, y: float) -> tuple[int, int]:
        return (self.origin[0] + int(x), self.origin[1] + int(y))


def clamp_rect(rect: tuple[int, int, int, int], width: int, height: int) -> tuple[int, int, int, int]:
    x1 = max(0, min(width - 1, int(rect[0])))
    y1 = max(0, min(height - 1, int(rect[1])))
    x2 = max(x1 + 1, min(width, int(rect[2])))
    y2 = max(y1 + 1, min(height, int(rect[3])))
    return (x1, y1, x2, y2)


def fixed_roi(frame: Frame) -> tuple[int, int, int, int]:
    x2, y2 = max(1, frame.width - 20), max(1, frame.height - ROI_BOTTOM_GAP)
    return clamp_rect((x2 - ROI_W, y2 - ROI_H, x2, y2), frame.width, frame.height)


def change_ratio(first: Any, second: Any, rect: tuple[int, int, int, int]) -> float:
    import numpy as np

    x1, y1, x2, y2 = rect
    a = first[y1:y2, x1:x2].astype(np.int16)
    b = second[y1:y2, x1:x2].astype(np.int16)
    if a.size == 0:
        return 0.0
    return float(np.mean(np.max(np.abs(a - b), axis=2) > 24))


def process_image_path(api: Win32, pid: int) -> str:
    handle = api.kernel32.OpenProcess(PROCESS_QUERY_LIMITED_INFORMATION, False, pid)
    if not handle:
        blocked("identity", "PID_NOT_OPENABLE")
    try:
        size = wintypes.DWORD(32768)
        buffer = ctypes.create_unicode_buffer(size.value)
        if not api.kernel32.QueryFullProcessImageNameW(handle, 0, buffer, ctypes.byref(size)):
            blocked("identity", "PID_IMAGE_UNKNOWN")
        return os.path.normcase(str(buffer.value))
    finally:
        api.kernel32.CloseHandle(handle)


def visible_windows(api: Win32, pid: int) -> list[tuple[int, str]]:
    found: list[tuple[int, str]] = []
    callback_type = ctypes.WINFUNCTYPE(wintypes.BOOL, ctypes.c_void_p, wintypes.LPARAM)

    @callback_type
    def visit(hwnd: int, _lparam: int) -> bool:
        owner = wintypes.DWORD()
        api.user32.GetWindowThreadProcessId(ctypes.c_void_p(hwnd), ctypes.byref(owner))
        if owner.value != pid or not api.user32.IsWindowVisible(ctypes.c_void_p(hwnd)):
            return True
        length = api.user32.GetWindowTextLengthW(ctypes.c_void_p(hwnd))
        buffer = ctypes.create_unicode_buffer(length + 1)
        api.user32.GetWindowTextW(ctypes.c_void_p(hwnd), buffer, len(buffer))
        found.append((int(hwnd), str(buffer.value)))
        return True

    api.user32.EnumWindows(visit, 0)
    return found


def select_window(api: Win32, pid: int, exe: Path) -> int:
    expected = os.path.normcase(str(exe.resolve(strict=True)))
    if process_image_path(api, pid) != expected:
        blocked("identity", "PID_EXE_MISMATCH")
    if exe.name.casefold() != "bot_workspace.exe":
        blocked("identity", "UNEXPECTED_EXE_NAME")
    windows = visible_windows(api, pid)
    if len(windows) != 1:
        blocked("identity", "WINDOW_NOT_UNIQUE", windows=len(windows))
    hwnd = windows[0][0]
    if api.user32.IsIconic(ctypes.c_void_p(hwnd)):
        blocked("identity", "WINDOW_MINIMIZED")
    rect = RECT()
    api.user32.GetClientRect(ctypes.c_void_p(hwnd), ctypes.byref(rect))
    if rect.right - rect.left < 640 or rect.bottom - rect.top < 400:
        blocked("identity", "CLIENT_TOO_SMALL")
    owner = wintypes.DWORD()
    api.user32.GetWindowThreadProcessId(ctypes.c_void_p(hwnd), ctypes.byref(owner))
    if owner.value != pid:
        blocked("identity", "HWND_OWNER_MISMATCH")
    return hwnd


def is_foreground(api: Win32, hwnd: int) -> bool:
    foreground = api.user32.GetForegroundWindow()
    if foreground is None or int(foreground) != int(hwnd):
        return False
    owner = wintypes.DWORD()
    api.user32.GetWindowThreadProcessId(ctypes.c_void_p(foreground), ctypes.byref(owner))
    return owner.value != 0


def require_foreground(api: Win32, hwnd: int, phase: str) -> None:
    if is_foreground(api, hwnd):
        return
    handle = ctypes.c_void_p(hwnd)
    if api.user32.IsIconic(handle):
        api.user32.ShowWindow(handle, SW_RESTORE)
    foreground = ctypes.c_void_p(api.user32.GetForegroundWindow() or 0)
    other_thread = api.user32.GetWindowThreadProcessId(foreground, None)
    own_thread = api.kernel32.GetCurrentThreadId()
    attached = False
    if other_thread and other_thread != own_thread:
        attached = bool(api.user32.AttachThreadInput(own_thread, other_thread, True))
    api.user32.BringWindowToTop(handle)
    api.user32.SetForegroundWindow(handle)
    deadline = time.monotonic() + 1.5
    while time.monotonic() < deadline and not is_foreground(api, hwnd):
        time.sleep(0.1)
    if attached:
        api.user32.AttachThreadInput(own_thread, other_thread, False)
    if not is_foreground(api, hwnd):
        # Fail closed: never type, click, scroll or read pixels with a
        # different window in the foreground.
        blocked(phase, "FOREGROUND_NOT_TARGET")


def send(api: Win32, entries: list[INPUT]) -> None:
    array = (INPUT * len(entries))(*entries)
    if api.user32.SendInput(len(entries), array, ctypes.sizeof(INPUT)) != len(entries):
        blocked("input", "SEND_INPUT_REJECTED")


def send_vk(api: Win32, vk: int) -> None:
    send(api, [INPUT(type=1, u=INPUTUNION(ki=KEYBDINPUT(wVk=vk, dwFlags=0)))])
    send(api, [INPUT(type=1, u=INPUTUNION(ki=KEYBDINPUT(wVk=vk, dwFlags=KEYEVENTF_KEYUP)))])


def send_unicode(api: Win32, text: str) -> None:
    for char in text:
        code = ord(char)
        units = [code] if code <= 0xFFFF else [
            0xD800 + ((code - 0x10000) >> 10), 0xDC00 + ((code - 0x10000) & 0x3FF)
        ]
        for unit in units:
            send(api, [INPUT(type=1, u=INPUTUNION(ki=KEYBDINPUT(wScan=unit, dwFlags=KEYEVENTF_UNICODE)))])
            send(api, [INPUT(type=1, u=INPUTUNION(ki=KEYBDINPUT(wScan=unit, dwFlags=KEYEVENTF_UNICODE | KEYEVENTF_KEYUP)))])
        time.sleep(0.008)


def select_all(api: Win32) -> None:
    down = INPUT(type=1, u=INPUTUNION(ki=KEYBDINPUT(wVk=VK_CONTROL, dwFlags=0)))
    key = INPUT(type=1, u=INPUTUNION(ki=KEYBDINPUT(wVk=ord("A"), dwFlags=0)))
    key_up = INPUT(type=1, u=INPUTUNION(ki=KEYBDINPUT(wVk=ord("A"), dwFlags=KEYEVENTF_KEYUP)))
    up = INPUT(type=1, u=INPUTUNION(ki=KEYBDINPUT(wVk=VK_CONTROL, dwFlags=KEYEVENTF_KEYUP)))
    send(api, [down, key, key_up, up])


def move_mouse(api: Win32, x: int, y: int) -> None:
    if not api.user32.SetCursorPos(int(x), int(y)):
        blocked("input", "CURSOR_MOVE_FAILED")


def click(api: Win32, hwnd: int, phase: str, x: int, y: int) -> None:
    require_foreground(api, hwnd, phase)
    move_mouse(api, x, y)
    time.sleep(0.05)
    send(api, [INPUT(type=0, u=INPUTUNION(mi=MOUSEINPUT(dwFlags=MOUSEEVENTF_LEFTDOWN)))])
    time.sleep(0.05)
    send(api, [INPUT(type=0, u=INPUTUNION(mi=MOUSEINPUT(dwFlags=MOUSEEVENTF_LEFTUP)))])
    time.sleep(0.15)
    if not is_foreground(api, hwnd):
        blocked(phase, "FOREGROUND_LOST_AFTER_CLICK")


def scroll_down(api: Win32, hwnd: int, phase: str, frame: Frame) -> None:
    require_foreground(api, hwnd, phase)
    move_mouse(api, *frame.screen(frame.width // 2, frame.height // 2))
    delta = ctypes.c_uint(-240).value  # DWORD view of a negative wheel notch
    send(api, [INPUT(type=0, u=INPUTUNION(mi=MOUSEINPUT(mouseData=delta, dwFlags=MOUSEEVENTF_WHEEL)))])
    time.sleep(0.25)


def capture(api: Win32, hwnd: int, phase: str) -> Frame:
    import numpy as np

    require_foreground(api, hwnd, phase)  # no pixels before the foreground guard
    rect = RECT()
    api.user32.GetClientRect(ctypes.c_void_p(hwnd), ctypes.byref(rect))
    width, height = rect.right - rect.left, rect.bottom - rect.top
    if width <= 0 or height <= 0:
        blocked(phase, "CLIENT_RECT_INVALID")
    origin = POINT(0, 0)
    api.user32.ClientToScreen(ctypes.c_void_p(hwnd), ctypes.byref(origin))
    screen_dc = api.user32.GetDC(None)
    if not screen_dc:
        blocked(phase, "SCREEN_DC_UNAVAILABLE")
    memory_dc = api.gdi32.CreateCompatibleDC(screen_dc)
    bitmap = api.gdi32.CreateCompatibleBitmap(screen_dc, width, height)
    if not memory_dc or not bitmap:
        blocked(phase, "CAPTURE_BITMAP_FAILED")
    old = api.gdi32.SelectObject(memory_dc, bitmap)
    try:
        if not api.gdi32.BitBlt(
            memory_dc, 0, 0, width, height, screen_dc,
            origin.x, origin.y, SRCCOPY | CAPTUREBLT,
        ):
            blocked(phase, "CLIENT_CAPTURE_FAILED")
        info = BITMAPINFO()
        info.bmiHeader.biSize = ctypes.sizeof(BITMAPINFOHEADER)
        info.bmiHeader.biWidth = width
        info.bmiHeader.biHeight = -height  # top-down rows
        info.bmiHeader.biPlanes = 1
        info.bmiHeader.biBitCount = 32
        raw = ctypes.create_string_buffer(width * height * 4)
        if api.gdi32.GetDIBits(
            memory_dc, bitmap, 0, height, raw, ctypes.byref(info), DIB_RGB_COLORS
        ) != height:
            blocked(phase, "DIB_READ_FAILED")
        bgra = np.frombuffer(raw.raw, dtype=np.uint8).reshape(height, width, 4)
        return Frame(np.ascontiguousarray(bgra[:, :, [2, 1, 0]]), (int(origin.x), int(origin.y)))
    finally:
        api.gdi32.SelectObject(memory_dc, old)
        api.gdi32.DeleteObject(bitmap)
        api.gdi32.DeleteDC(memory_dc)
        api.user32.ReleaseDC(None, screen_dc)


@dataclass(frozen=True)
class OcrItem:
    text: str
    box: tuple[int, int, int, int]
    score: float

    @property
    def normalized(self) -> str:
        return norm(self.text)


def load_ocr() -> Any:
    try:
        import rapidocr
        from rapidocr import RapidOCR
    except Exception:
        blocked("prerequisite", "RAPIDOCR_UNAVAILABLE")
    root = Path(rapidocr.__file__).resolve().parent
    bundled = {path.name for path in root.rglob("*.onnx")}
    required = {
        "PP-OCRv6_det_small.onnx",
        "PP-OCRv6_rec_small.onnx",
        "ch_ppocr_mobile_v2.0_cls_mobile.onnx",
    }
    if not required.issubset(bundled):
        blocked("prerequisite", "BUNDLED_OCR_MODELS_MISSING")
    try:
        return RapidOCR()  # documented defaults; no model path override
    except Exception:
        blocked("prerequisite", "RAPIDOCR_INIT_FAILED")


def parse_ocr(result: Any, evidence: dict[str, Any]) -> list[OcrItem]:
    """rapidocr>=3 RapidOCROutput: .boxes (N,4,2), .txts, .scores."""
    if result is None:
        return []
    boxes, txts, scores = result.boxes, result.txts, result.scores
    items: list[OcrItem] = []
    for box, text, score in zip(boxes, txts, scores):
        try:
            xs = [float(point[0]) for point in box]
            ys = [float(point[1]) for point in box]
            items.append(OcrItem(
                str(text),
                (int(min(xs)), int(min(ys)), int(max(xs)) + 1, int(max(ys)) + 1),
                float(score),
            ))
        except (IndexError, TypeError, ValueError):
            continue
    evidence["ocr_boxes"] += len(items)
    return items


def read_ocr_png(engine: Any, png: bytes, evidence: dict[str, Any]) -> list[OcrItem]:
    try:
        result = engine(png)  # PNG bytes are supported by rapidocr v3
    except Exception:
        blocked("ocr", "OCR_INFERENCE_FAILED")
    return parse_ocr(result, evidence)


def read_ocr(engine: Any, frame: Frame, evidence: dict[str, Any]) -> list[OcrItem]:
    return read_ocr_png(engine, frame.png(), evidence)


def find_text(items: list[OcrItem], needle: str, min_score: float = 0.45) -> list[OcrItem]:
    wanted = norm(needle)
    return [item for item in items if wanted and wanted in item.normalized and item.score >= min_score]


def unique_text(items: list[OcrItem], needle: str, phase: str) -> OcrItem:
    hits = find_text(items, needle)
    if len(hits) != 1:
        blocked(phase, "TEXT_NOT_UNIQUE", hits=len(hits))
    return hits[0]


def joined_contains(items: list[OcrItem], needle: str) -> bool:
    return norm(needle) in norm("".join(item.text for item in items))


def center_of(box: tuple[int, int, int, int]) -> tuple[int, int]:
    return ((box[0] + box[2]) // 2, (box[1] + box[3]) // 2)


def expanded(box: tuple[int, int, int, int], px: int, py: int) -> tuple[int, int, int, int]:
    return (box[0] - px, box[1] - py, box[2] + px, box[3] + py)


def has_cjk(text: str) -> bool:
    return any("\u4e00" <= char <= "\u9fff" for char in text)


def guard_ocr_page(frame: Frame, items: list[OcrItem], phase: str, evidence: dict[str, Any]) -> None:
    evidence[phase + "_ocr_items"] = len(items)
    if any(has_cjk(item.text) for item in items):
        return
    import numpy as np

    if np.std(frame.rgb.astype(np.int16)) < 3.0:
        blocked(phase, "FOREGROUND_CAPTURE_BLANK")
    blocked(phase, "PAGE_TEXT_UNRECOGNIZED")


def find_on_page(
    api: Win32, hwnd: int, engine: Any, needle: str, phase: str,
    evidence: dict[str, Any],
) -> tuple[Frame, OcrItem]:
    """Locate a selector, scrolling with real wheel input when off-screen."""
    for attempt in range(MAX_SCROLLS + 1):
        frame = capture(api, hwnd, phase)
        items = read_ocr(engine, frame, evidence)
        if attempt == 0:
            guard_ocr_page(frame, items, phase, evidence)
        hits = find_text(items, needle)
        if len(hits) > 1:
            blocked(phase, "TEXT_NOT_UNIQUE", hits=len(hits))
        if len(hits) == 1:
            evidence[phase + "_scrolls"] = attempt
            return frame, hits[0]
        scroll_down(api, hwnd, phase, frame)
    blocked(phase, "TEXT_NOT_VISIBLE", scrolls=MAX_SCROLLS)


def click_item(api: Win32, hwnd: int, phase: str, frame: Frame, item: OcrItem) -> None:
    click(api, hwnd, phase, *frame.screen(*center_of(item.box)))


def confirm_visual_change(
    api: Win32, hwnd: int, phase: str, before: Frame,
    rect: tuple[int, int, int, int], threshold: float, evidence: dict[str, Any],
) -> None:
    time.sleep(0.25)
    after = capture(api, hwnd, phase)
    ratio = change_ratio(before.rgb, after.rgb, clamp_rect(rect, before.width, before.height))
    evidence[phase + "_pixel_delta"] = round(ratio, 4)
    if ratio < threshold:
        blocked(phase, "VISUAL_CHANGE_NOT_OBSERVED")


def detect_composer_field(frame: Frame) -> tuple[int, int, int, int] | None:
    import numpy as np

    top = max(0, frame.height - 160)
    band = frame.rgb[top:]
    palette: dict[tuple[int, int, int], int] = {}
    for y in range(0, band.shape[0], 3):
        for x in range(0, band.shape[1], 3):
            r, g, b = (int(value) for value in band[y, x])
            key = (r // 16, g // 16, b // 16)
            palette[key] = palette.get(key, 0) + 1
    if not palette:
        return None
    bg = max(palette, key=palette.get)
    bg_rgb = np.array([bg[0] * 16, bg[1] * 16, bg[2] * 16], dtype=np.int16)
    mask = np.max(np.abs(band.astype(np.int16) - bg_rgb), axis=2) > 28
    min_span = max(120, frame.width // 3)
    rows: list[tuple[int, int, int]] = []
    for y in range(mask.shape[0]):
        padded = np.concatenate(([False], mask[y], [False]))
        changes = np.flatnonzero(padded[1:] != padded[:-1])
        if changes.size < 2:
            continue
        starts, ends = changes[0::2], changes[1::2]
        index = int(np.argmax(ends - starts))
        if int(ends[index] - starts[index]) >= min_span:
            rows.append((y + top, int(starts[index]), int(ends[index])))
    groups: list[list[tuple[int, int, int]]] = []
    for row in rows:
        if groups and row[0] <= groups[-1][-1][0] + 2 and abs(row[1] - groups[-1][-1][1]) < 40:
            groups[-1].append(row)
        else:
            groups.append([row])
    boxes = [
        (min(r[1] for r in group), group[0][0], max(r[2] for r in group), group[-1][0] + 1)
        for group in groups
    ]
    boxes = [box for box in boxes if 28 <= box[3] - box[1] <= 90 and box[2] - box[0] >= min_span]
    return boxes[0] if len(boxes) == 1 else None


def locate_composer(
    api: Win32, hwnd: int, phase: str, frame: Frame, items: list[OcrItem],
    evidence: dict[str, Any],
) -> tuple[int, int, int, int]:
    hint = find_text(items, COMPOSER_HINT)
    visual = detect_composer_field(frame)
    evidence["composer_hint_hits"] = len(hint)
    evidence["composer_visual_boxes"] = 0 if visual is None else 1
    if len(hint) > 1:
        blocked(phase, "COMPOSER_HINT_AMBIGUOUS")
    if hint and visual and abs(center_of(hint[0].box)[1] - center_of(visual)[1]) > 36:
        blocked(phase, "COMPOSER_GEOMETRY_DISAGREEMENT")
    if hint:
        return hint[0].box
    if visual:
        return visual
    blocked(phase, "COMPOSER_NOT_VISIBLE")


def confirm_send_affordance(
    api: Win32, hwnd: int, engine: Any, phase: str, frame: Frame, items: list[OcrItem],
    composer_box: tuple[int, int, int, int], evidence: dict[str, Any], limits: list[str],
) -> None:
    """Corroborate 发送 by hover tooltip; ambiguity is refused, absence a limit."""
    direct = find_text(items, SEND_LABEL)
    evidence["send_direct_hits"] = len(direct)
    if len(direct) > 1:
        blocked(phase, "SEND_LABEL_AMBIGUOUS")
    if len(direct) == 1:
        evidence["send_label_visible"] = 1
        return
    y = center_of(composer_box)[1]
    candidates: list[tuple[int, int]] = []
    for x in (frame.width - 24, frame.width - 32, frame.width - 40, composer_box[2] + 24):
        if 0 < x < frame.width and 0 < y < frame.height and (x, y) not in candidates:
            candidates.append((x, y))
    confirmed: list[tuple[int, int]] = []
    for x, y in candidates:
        move_mouse(api, *frame.screen(x, y))
        found = False
        for _ in range(4):
            time.sleep(0.3)
            here = capture(api, hwnd, phase)
            roi = clamp_rect((x - 150, y - 70, x + 150, y + 70), here.width, here.height)
            if len(find_text(read_ocr_png(engine, here.crop_png(roi), evidence), SEND_LABEL)) == 1:
                found = True
                break
        if found:
            confirmed.append((x, y))
        move_mouse(api, *frame.screen(frame.width // 2, max(0, y - 60)))
        time.sleep(0.2)
    evidence["send_tooltip_hits"] = len(confirmed)
    if len(confirmed) > 1:
        blocked(phase, "SEND_LABEL_AMBIGUOUS")
    if not confirmed:
        limits.append("SEND_TOOLTIP_NOT_OBSERVED")


def read_records(data: Path, kind: str, evidence: dict[str, Any], key: str) -> list[tuple[int, dict[str, Any]]]:
    """Read-only SQLite access; never opens a writable connection."""
    path = data / "workspace.sqlite3"
    if not path.is_file():
        evidence[key] = 0
        return []
    try:
        connection = sqlite3.connect(path.resolve(strict=True).as_uri() + "?mode=ro", uri=True, timeout=3.0)
        try:
            connection.execute("PRAGMA query_only = ON")
            rows = connection.execute(
                "SELECT seq, body FROM workspace_records WHERE kind = ? ORDER BY seq", (kind,)
            ).fetchall()
        finally:
            connection.close()
    except sqlite3.Error:
        evidence[key] = 0
        return []
    parsed: list[tuple[int, dict[str, Any]]] = []
    for seq, body in rows:
        try:
            value = json.loads(body)
        except (TypeError, ValueError):
            continue
        if isinstance(value, dict):
            parsed.append((int(seq), value))
    evidence[key] = len(parsed)
    return parsed


def require_supervisor_key(data: Path, evidence: dict[str, Any]) -> None:
    rows = read_records(data, "bot", evidence, "db_bot_records")
    keys = [body.get("id") for _, body in rows if body.get("id") == "supervisor"]
    evidence["db_supervisor_key"] = len(keys)
    if len(keys) != 1:
        failed("supervisor", "SUPERVISOR_KEY_NOT_UNIQUE" if keys else "SUPERVISOR_KEY_MISSING")


def db_baseline(data: Path, marker: str, evidence: dict[str, Any]) -> int:
    rows = read_records(data, "message", evidence, "db_message_rows_baseline")
    markers = [
        seq for seq, body in rows
        if body.get("author") == "bot" and marker in str(body.get("text", ""))
    ]
    evidence["db_baseline_marker_rows"] = len(markers)
    if markers:
        blocked("baseline", "DB_BASELINE_MARKER_PRESENT")
    return max((seq for seq, _ in rows), default=0)


def persisted_reply(
    data: Path, baseline_seq: int, prompt: str, evidence: dict[str, Any]
) -> str | None:
    rows = read_records(data, "message", evidence, "db_message_rows_final")
    prompts = [
        (seq, body["id"])
        for seq, body in rows
        if seq > baseline_seq
        and body.get("author") == "user"
        and body.get("botId") == "supervisor"
        and body.get("text") == prompt
        and isinstance(body.get("id"), str)
        and body["id"]
    ]
    evidence["db_prompt_rows"] = len(prompts)
    evidence["db_reply_rows"] = 0
    if len(prompts) != 1:
        return None
    prompt_seq, prompt_id = prompts[0]
    replies = [
        body["text"]
        for seq, body in rows
        if seq > prompt_seq
        and body.get("author") == "bot"
        and body.get("status") == "complete"
        and body.get("botId") == "supervisor"
        and body.get("authorBotId") == "supervisor"
        and body.get("replyToMessageId") == prompt_id
        and isinstance(body.get("text"), str)
        and body["text"].strip()
    ]
    evidence["db_reply_rows"] = len(replies)
    return replies[0] if len(replies) == 1 else None


def visible_reply_hits(
    items: list[OcrItem], reply: str, prompt: str, baseline: set[str], composer_top: int
) -> list[OcrItem]:
    body = norm(reply)
    excluded = baseline | {norm(prompt), norm(SUPERVISOR), norm(COMPOSER_HINT), norm(SEND_LABEL)}
    # The test prompts and intended replies are English; native status labels are not.
    return [
        item for item in items
        if item.box[3] <= composer_top + 12
        and (text := item.normalized).isascii()
        and any(char.isalpha() for char in text)
        and not any(text in entry for entry in excluded)
        and ((len(text) >= 4 and text == body) or (len(text) >= 12 and text in body))
    ]

def read_configuration(data: Path, args: argparse.Namespace) -> None:
    try:
        payload = json.loads((data / "model.json").read_text(encoding="utf-8"))
    except (OSError, ValueError):
        failed("config", "MODEL_JSON_UNREADABLE")
    if not isinstance(payload, dict):
        failed("config", "MODEL_JSON_SHAPE")
    if payload.get("provider") != args.provider.strip().casefold():
        failed("config", "PROVIDER_MISMATCH")
    if payload.get("model") != args.model.strip():
        failed("config", "MODEL_MISMATCH")
    if payload.get("authSource") != "localOmp":
        failed("config", "AUTH_SOURCE_MISMATCH")


def save_evidence_image(path: Path | None, payload: bytes) -> None:
    if path is None:
        return
    try:
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_bytes(payload)
    except OSError:
        blocked("evidence", "IMAGE_WRITE_FAILED")


def run(args: argparse.Namespace, evidence: dict[str, Any], limits: list[str]) -> None:
    if sys.platform != "win32":
        blocked("prerequisite", "NOT_WINDOWS")
    if (
        os.environ.get("GITHUB_ACTIONS") != "true"
        or os.environ.get("RUNNER_ENVIRONMENT") != "github-hosted"
        or os.environ.get("PROCESSOR_ARCHITECTURE") != "AMD64"
    ):
        blocked("prerequisite", "NOT_DISPOSABLE_HOSTED_WIN_X64")
    runner_temp = os.environ.get("RUNNER_TEMP")
    if not runner_temp or not os.path.isabs(runner_temp):
        blocked("prerequisite", "RUNNER_TEMP_ABSENT")
    exe, data = args.exe, args.data
    if not exe.is_absolute() or not exe.is_file():
        blocked("prerequisite", "EXE_NOT_FILE")
    if not data.is_absolute() or not data.is_dir():
        blocked("prerequisite", "DATA_NOT_ABSOLUTE_DIR")
    resolved_data, resolved_temp = data.resolve(strict=True), Path(runner_temp).resolve(strict=True)
    try:
        isolated = os.path.commonpath([str(resolved_data), str(resolved_temp)]) == str(resolved_temp)
    except ValueError:
        isolated = False
    if not isolated:
        blocked("prerequisite", "DATA_NOT_ISOLATED")
    if (resolved_data / "model.json").exists():
        blocked("prerequisite", "NOT_FIRST_RUN_DATA")
    for label, candidate in (("receipt", args.receipt), ("image", args.image)):
        if candidate is None:
            continue
        if not candidate.is_absolute():
            blocked("prerequisite", label.upper() + "_NOT_ABSOLUTE")
        try:
            inside = os.path.commonpath([str(candidate.resolve(False)), str(resolved_data)]) == str(resolved_data)
        except ValueError:
            inside = False
        if inside:
            blocked("prerequisite", label.upper() + "_INSIDE_APP_DATA")
    if not re.fullmatch(r"[\x21-\x7e]{1,120}", args.provider.strip()):
        blocked("prerequisite", "PROVIDER_NOT_ASCII_IDENTIFIER")
    if not re.fullmatch(r"[\x21-\x7e]{1,120}", args.model.strip()):
        blocked("prerequisite", "MODEL_NOT_ASCII_IDENTIFIER")

    api = Win32()
    make_dpi_aware()
    hwnd = select_window(api, args.pid, exe)
    evidence["hwnd"] = hwnd
    require_foreground(api, hwnd, "guard")
    engine = load_ocr()

    # --- first-run settings; labels may require normal downward scrolling ---
    frame, title = find_on_page(api, hwnd, engine, TITLE, "settings", evidence)
    evidence["title_hits"] = 1
    radio_frame, radio = find_on_page(api, hwnd, engine, LOCAL_OMP, "radio", evidence)
    click_item(api, hwnd, "radio", radio_frame, radio)
    confirm_visual_change(
        api, hwnd, "radio", radio_frame, expanded(radio.box, 26, 12), 0.01, evidence
    )

    for label, value in (("provider", args.provider.strip()), ("model", args.model.strip())):
        label_frame, label_item = find_on_page(
            api, hwnd, engine, PROVIDER_LABEL if label == "provider" else MODEL_LABEL,
            label, evidence,
        )
        click_item(api, hwnd, label, label_frame, label_item)
        time.sleep(0.12)
        select_all(api)
        send_unicode(api, value)
        time.sleep(0.2)
        typed = read_ocr(engine, capture(api, hwnd, label), evidence)
        if not joined_contains(typed, value):
            evidence[label + "_retyped"] = 1
            click_item(api, hwnd, label, label_frame, label_item)
            time.sleep(0.12)
            select_all(api)
            send_unicode(api, value)
            time.sleep(0.2)
            typed = read_ocr(engine, capture(api, hwnd, label), evidence)
        if not joined_contains(typed, value):
            blocked(label, "FIELD_TEXT_NOT_CONFIRMED")

    privacy_frame, privacy = find_on_page(api, hwnd, engine, PRIVACY_LABEL, "privacy", evidence)
    click_item(api, hwnd, "privacy", privacy_frame, privacy)
    confirm_visual_change(
        api, hwnd, "privacy", privacy_frame,
        (privacy.box[0] - 30, privacy.box[1] - 8, privacy.box[0] + 6, privacy.box[3] + 8),
        0.002, evidence,
    )
    save_frame, save = find_on_page(api, hwnd, engine, SAVE_LABEL, "save", evidence)
    click_item(api, hwnd, "save", save_frame, save)
    evidence["save_invoked"] = 1

    # --- workspace after save ----------------------------------------------
    deadline = time.monotonic() + SETTINGS_TIMEOUT_S
    composer_box: tuple[int, int, int, int] | None = None
    while time.monotonic() < deadline:
        frame = capture(api, hwnd, "chat")
        items = read_ocr(engine, frame, evidence)
        gone = not find_text(items, TITLE) and not find_text(items, SAVE_LABEL)
        evidence["supervisor_hits"] = len(find_text(items, SUPERVISOR))
        if gone and evidence["supervisor_hits"] >= 1:
            composer_box = locate_composer(api, hwnd, "chat", frame, items, evidence)
            break
        time.sleep(POLL_S)
    if composer_box is None:
        probe = read_ocr(engine, capture(api, hwnd, "chat"), evidence)
        if find_text(probe, TITLE) or find_text(probe, SAVE_LABEL):
            failed("chat", "SETTINGS_NOT_CLEARED")
        blocked("chat", "SUPERVISOR_OR_COMPOSER_NOT_VISIBLE")

    read_configuration(resolved_data, args)
    evidence["config_verified"] = 1
    require_supervisor_key(resolved_data, evidence)
    prompt, prompt_fragment, marker = first_chat_fixture(args.model)
    marker_normalized = norm(marker)

    # --- baseline with prompt present, before send -------------------------
    click_item(api, hwnd, "composer", frame, OcrItem(COMPOSER_HINT, composer_box, 1.0))
    time.sleep(0.12)
    select_all(api)
    send_unicode(api, prompt)
    time.sleep(0.25)
    baseline_frame = capture(api, hwnd, "baseline")
    baseline_items = read_ocr(engine, baseline_frame, evidence)
    baseline_norm = {item.normalized for item in baseline_items}
    evidence["baseline_boxes"] = len(baseline_items)
    if any(marker_normalized in text for text in baseline_norm):
        blocked("baseline", "BASELINE_MARKER_PRESENT")
    if not joined_contains(baseline_items, prompt_fragment):
        blocked("baseline", "PROMPT_NOT_CONFIRMED")
    baseline_seq = db_baseline(resolved_data, marker, evidence)
    witness = WindowsGuiRuntimeReceipt(resolved_data, args.metrics_port)
    witness.preflight()

    confirm_send_affordance(
        api, hwnd, engine, "send", baseline_frame, baseline_items, composer_box, evidence, limits
    )
    require_foreground(api, hwnd, "send")
    send_vk(api, VK_RETURN)  # composer.dart: plain Enter sends; no Shift/Ctrl
    evidence["send_invoked"] = 1

    # Capture a rendered real reply independently of marker obedience.
    deadline = time.monotonic() + REPLY_TIMEOUT_S
    visible_hits, marker_hits, reply_frame, reply = 0, 0, None, None
    try:
        while time.monotonic() < deadline:
            runtime = evidence["runtime"] = witness.sample()
            snapshot = runtime.get("latest", {}).get("snapshot", {})
            reply = persisted_reply(resolved_data, baseline_seq, prompt, evidence)
            if (
                reply is not None
                and snapshot.get("attempt_records") == 1
                and snapshot.get("input_states") == {"done": 1}
                and snapshot.get("session_file_records") == 1
            ):
                frame = capture(api, hwnd, "reply")
                items = read_ocr(engine, frame, evidence)
                fresh = visible_reply_hits(items, reply, prompt, baseline_norm, composer_box[1])
                if fresh:
                    visible_hits, reply_frame = len(fresh), frame
                    marker_hits = sum(item.normalized == marker_normalized for item in fresh)
                    break
            time.sleep(POLL_S)
    finally:
        evidence["runtime"] = witness.sample(force=True)
    evidence["marker_hits"] = marker_hits
    evidence["db_reply_confirmed"] = int(reply is not None)
    evidence["db_marker_exact"] = int(reply == marker)
    evidence["visible_reply_confirmed"] = int(visible_hits > 0)
    evidence["visible_reply_hits"] = visible_hits
    if reply is None:
        failed("reply", "PERSISTED_REPLY_NOT_CONFIRMED")
    if not visible_hits or reply_frame is None:
        failed("reply", "VISIBLE_ASSISTANT_BODY_NOT_CONFIRMED")
    if reply != marker:
        # Keep mismatching model text out of the uploaded screenshot and receipt.
        failed("reply", "EXACT_MARKER_MISMATCH")
    if not marker_hits:
        failed("reply", "MARKER_NOT_OBSERVED")
    save_evidence_image(args.image, reply_frame.crop_png(fixed_roi(reply_frame)))
    evidence["roi_saved"] = int(args.image is not None)


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--pid", type=int, required=True, help="already-running QA app PID")
    parser.add_argument("--exe", type=Path, required=True, help="exact installed bot_workspace.exe")
    parser.add_argument(
        "--data", "--data-dir", dest="data", type=Path, required=True,
        help="absolute isolated app-data directory under RUNNER_TEMP",
    )
    parser.add_argument("--provider", required=True, help="expected saved provider identifier")
    parser.add_argument("--model", required=True, help="expected saved model identifier")
    parser.add_argument("--metrics-port", type=int, required=True, help="isolated local model server metrics port")
    parser.add_argument("--receipt", type=Path, required=True, help="absolute output receipt path")
    parser.add_argument("--image", type=Path, help="optional fixed synthetic-only ROI PNG path")
    return parser


def main(argv: list[str] | None = None) -> int:
    args = build_parser().parse_args(argv)
    evidence: dict[str, Any] = {
        "ocr_boxes": 0, "supervisor_hits": 0, "marker_hits": 0,
    }
    limits: list[str] = []
    try:
        run(args, evidence, limits)
        status, phase, reason, extra = "ok", "complete", "ALL_POSTCONDITIONS_OBSERVED", {}
    except Verdict as verdict:
        status, phase, reason, extra = verdict.status, verdict.phase, verdict.reason, verdict.extra
    except Exception as exc:  # never leak raw OCR text or message bodies
        status, phase, reason, extra = "fail", "main", type(exc).__name__, {}
    payload: dict[str, Any] = {
        "schema": SCHEMA,
        "status": status,
        "phase": phase,
        "reason": reason,
        "provider": args.provider,
        "model": args.model,
        "marker": first_chat_fixture(args.model)[2],
        "evidence": evidence,
        "evidence_limits": limits,
    }
    payload.update(extra)
    line = json.dumps(payload, sort_keys=True, separators=(",", ":"), ensure_ascii=False)
    print(line, flush=True)
    try:
        args.receipt.parent.mkdir(parents=True, exist_ok=True)
        args.receipt.write_text(line + "\n", encoding="utf-8")
    except OSError:
        return EXIT_SKIP if status == "skip" else EXIT_FAIL
    return {"ok": EXIT_OK, "skip": EXIT_SKIP, "fail": EXIT_FAIL}[status]


if __name__ == "__main__":
    sys.exit(main())
