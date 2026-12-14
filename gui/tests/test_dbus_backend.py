#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""DBusBackend 纯逻辑测试（无 GTK 显示）。

D-Bus 交互不落真总线：名称监视器经 mock.patch 注入 fake watcher，连接经
_FakeConn 空转；启动超时用注入的 1s 定时真实跑过 GLib 主循环验证。
覆盖：friendly_dbus_error 的错误名解析/文案、AddSource 载荷（enabled）、
用量轮询前缀（logs:）、启动超时报告守护进程缺席、重试恢复。
"""

import json
import os
import sys
import unittest
from unittest import mock

sys.path.insert(0, os.path.join(
    os.path.dirname(os.path.dirname(os.path.abspath(__file__))), "src"))

import gi  # noqa: E402

gi.require_version("Gio", "2.0")
gi.require_version("GLib", "2.0")
from gi.repository import Gio, GLib  # noqa: E402

import backend  # noqa: E402
from backend import DBusBackend, friendly_dbus_error, BUS_NAME  # noqa: E402


class _FakeConn:
    """_attach 需要的最小连接面：订阅/属性读取全部空转。"""

    def connect(self, *_a):
        return 1

    def signal_subscribe(self, *_a):
        return 2

    def signal_unsubscribe(self, *_a):
        return None

    def call_sync(self, *_a):
        raise GLib.Error("unit test: no daemon behind this fake")


class FriendlyDbusErrorTest(unittest.TestCase):
    def test_invalid_args_keeps_daemon_detail(self):
        err = friendly_dbus_error(GLib.Error(
            "GDBus.Error:org.freedesktop.DBus.Error.InvalidArgs: type must "
            "be one of openai, openai-responses, anthropic"))
        self.assertEqual(err.kind, "InvalidArgs")
        self.assertEqual(err.message,
                         "type must be one of openai, openai-responses, "
                         "anthropic")

    def test_failed_keeps_daemon_detail(self):
        err = friendly_dbus_error(GLib.Error(
            "GDBus.Error:org.freedesktop.DBus.Error.Failed: "
            "add source: boom"))
        self.assertEqual(err.kind, "Failed")
        self.assertEqual(err.message, "add source: boom")

    def test_custom_name_splits_kind_and_detail(self):
        err = friendly_dbus_error(GLib.Error(
            "GDBus.Error:io.kleinia.ModelGateway.NoSuchSource: no source 3"))
        self.assertEqual(err.kind, "NoSuchSource")
        self.assertEqual(err.message, "no source 3")

    def test_not_authorized_friendly_text(self):
        err = friendly_dbus_error(GLib.Error(
            "GDBus.Error:io.kleinia.ModelGateway.NotAuthorized: "
            "polkit denied action io.kleinia.llmgw.manage for pid 99"))
        self.assertEqual(err.kind, "NotAuthorized")
        self.assertEqual(
            err.message, "Permission denied (polkit authorization failed)")

    def test_access_denied_friendly_text(self):
        err = friendly_dbus_error(GLib.Error(
            "GDBus.Error:org.freedesktop.DBus.Error.AccessDenied: nope"))
        self.assertEqual(
            err.message, "Permission denied (polkit authorization failed)")

    def test_name_without_detail(self):
        err = friendly_dbus_error(GLib.Error(
            "GDBus.Error:org.freedesktop.DBus.Error.UnknownMethod:"))
        self.assertEqual(err.kind, "UnknownMethod")
        self.assertEqual(err.message,
                         "org.freedesktop.DBus.Error.UnknownMethod")

    def test_bare_message_passthrough(self):
        err = friendly_dbus_error(GLib.Error("remote peer closed"))
        self.assertEqual(err.kind, "Failed")
        self.assertEqual(err.message, "remote peer closed")


class AddSourcePayloadTest(unittest.TestCase):
    def test_add_source_sends_enabled(self):
        b = DBusBackend()
        captured = {}

        def fake_call(_iface, method, params, _reply_type):
            captured["method"] = method
            captured["payload"] = json.loads(params.unpack()[0])

            class _Result:
                def unpack(self):
                    return (7,)

            return _Result()

        b._call = fake_call
        src = b.add_source({"name": "s1", "type": "openai",
                            "base_url": "https://x.example/v1",
                            "enabled": False, "models": []})
        self.assertEqual(captured["method"], "AddSource")
        self.assertFalse(captured["payload"]["enabled"])
        self.assertFalse(src.enabled)
        self.assertEqual(src.id, 7)

    def test_add_source_defaults_enabled(self):
        b = DBusBackend()
        payload = {}

        def fake_call(_iface, _method, params, _reply_type):
            payload.update(json.loads(params.unpack()[0]))

            class _Result:
                def unpack(self):
                    return (1,)

            return _Result()

        b._call = fake_call
        b.add_source({"name": "s2", "type": "openai",
                      "base_url": "https://x.example/v1", "models": []})
        self.assertTrue(payload["enabled"])


class UsagePollTest(unittest.TestCase):
    def test_usage_poll_covers_logs_cache(self):
        b = DBusBackend()
        b._conn = object()          # 非 None 即视为已连接
        refilled = []
        b._refill_bg = refilled.append
        fresh = (100.0, [], 2.0, lambda: [], "usage-changed")
        b._cache["logs:24:0:50:{}"] = list(fresh)
        b._cache["sources"] = [100.0, [], 2.0, lambda: [], "sources-changed"]
        cont = b._poll_tick(("hist", "stats", "recent", "logs"))
        self.assertIn("logs:24:0:50:{}", refilled)
        self.assertNotIn("sources", refilled)
        self.assertEqual(cont, GLib.SOURCE_CONTINUE)


class StartupWatchTest(unittest.TestCase):
    """启动超时与重试（fake 名称监视器 + 注入的 1s 超时）。"""

    def _watchers_patch(self, watchers):
        def fake_watch(_bus_type, _name, _flags, appeared, vanished):
            watchers.append((appeared, vanished))
            return len(watchers)

        return (mock.patch.object(Gio, "bus_watch_name", fake_watch),
                mock.patch.object(Gio, "bus_unwatch_name", lambda _wid: None))

    def test_absent_daemon_times_out(self):
        b = DBusBackend()
        reasons = []
        loop = GLib.MainLoop()

        def on_disconnected(_b, reason):
            reasons.append(reason)
            loop.quit()

        b.connect("disconnected", on_disconnected)
        patch_watch, patch_unwatch = self._watchers_patch([])
        with patch_watch, patch_unwatch, \
                mock.patch.object(backend, "STARTUP_TIMEOUT_SECONDS", 1):
            b.initialize()
            GLib.timeout_add_seconds(10, loop.quit)   # 兜底
            loop.run()
        self.assertEqual(reasons, ["llmgwd is not running on the system bus"])

    def test_connect_cancels_startup_timeout(self):
        b = DBusBackend()
        events = []
        b.connect("disconnected",
                  lambda _b, reason: events.append(("disconnected", reason)))
        b.connect("connected", lambda *_a: events.append(("connected", "")))
        watchers = []
        patch_watch, patch_unwatch = self._watchers_patch(watchers)
        with patch_watch, patch_unwatch, \
                mock.patch.object(backend, "STARTUP_TIMEOUT_SECONDS", 1):
            b.initialize()
            appeared, _vanished = watchers[-1]
            appeared(_FakeConn(), BUS_NAME, ":1.0")   # 守护进程立刻出现
            self.assertEqual(events, [("connected", "")])
            self.assertIsNone(b._startup_id)          # 定时器已被连接撤销
            loop = GLib.MainLoop()
            GLib.timeout_add_seconds(3, loop.quit)    # 跑过 1s 超时点
            loop.run()
            self.assertEqual(events, [("connected", "")])   # 无迟到断开
            b._teardown()                             # 撤掉轮询定时器

    def test_retry_rearms_watcher_and_connects(self):
        b = DBusBackend()
        events = []
        loop = GLib.MainLoop()

        def on_disconnected(_b, reason):
            events.append(("disconnected", reason))
            loop.quit()

        b.connect("disconnected", on_disconnected)
        b.connect("connected", lambda *_a: events.append(("connected", "")))
        watchers = []
        patch_watch, patch_unwatch = self._watchers_patch(watchers)
        with patch_watch, patch_unwatch, \
                mock.patch.object(backend, "STARTUP_TIMEOUT_SECONDS", 1):
            b.initialize()
            GLib.timeout_add_seconds(10, loop.quit)
            loop.run()                     # 守护进程不在 → 超时断开
            self.assertEqual(events[-1],
                             ("disconnected",
                              "llmgwd is not running on the system bus"))
            self.assertEqual(len(watchers), 1)
            b.reconnect()                  # Banner 重试 → 重新武装监视器
            self.assertEqual(len(watchers), 2)
            self.assertIsNotNone(b._startup_id)
            watchers[-1][0](_FakeConn(), BUS_NAME, ":1.0")   # 守护进程出现
            self.assertEqual(events[-1], ("connected", ""))
            self.assertIsNone(b._startup_id)
            b._teardown()

    def test_p2p_failure_reports_disconnected(self):
        b = DBusBackend(address="unix:path=/nonexistent-kleinos-gui-test")
        reasons = []
        b.connect("disconnected", lambda _b, r: reasons.append(r))
        b.initialize()
        self.assertEqual(len(reasons), 1)
        self.assertTrue(reasons[0].startswith("Peer connection failed"))


if __name__ == "__main__":
    unittest.main()
