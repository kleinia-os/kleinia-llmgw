#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""fmt.py — 数字格式化工具（纯 stdlib，无 GTK；tests/test_fmt.py 覆盖）。

约定（通用用量页惯例）：
  * token：1.2K / 3.4M（大写单位，一位小数）
  * 成本：$0.004（3 位小数）；无价（None）→ "—"
  * 延迟：自适应单位 850 ms / 1.2 s
  * 相对时间：刚刚 / 5 分钟前 / 3 小时前 / 昨天 / 7 天前
  * 绝对时间：本地 14:00:05；不是当天则 10-28 14:00:05
  * 图表时间轴：固定 count 个桶铺满所选窗口（缺失桶补零），小时桶标签按
    本地时刻、日桶标签按日期
  * 错误率/占比：0..1 分数 → 12.3%（一位小数）
  * 环比角标：↑ +10.0% / ↓ -3.2% / 新（前窗口无数据，走 _() 翻译）/
    None（无可比）
"""

import time
from datetime import datetime, timedelta

from i18n import _  # noqa: E402  （相对时间等单位文案随界面语言）


# ---------------------------------------------------------------------------
# token / 成本
# ---------------------------------------------------------------------------
def fmt_tokens(value):
    """token 数人性化：0、940、1.2K、3.4M、1.1G；坏值 → "—"。"""
    try:
        v = float(value)
    except (TypeError, ValueError):
        return "—"
    if v < 0:
        return "—"
    for unit, factor in (("", 1), ("K", 1e3), ("M", 1e6), ("G", 1e9)):
        if v < 1000 or unit == "G":
            if unit == "":
                return "{:,}".format(int(round(v)))
            return "%.1f%s" % (v, unit)
        v /= 1000.0
    return "%.1fG" % v


def fmt_cost(value):
    """成本 $0.004（3 位小数）；None → "—"（无价表）。"""
    if value is None:
        return "—"
    try:
        v = float(value)
    except (TypeError, ValueError):
        return "—"
    if v < 0:
        return "—"
    return "$%.3f" % v


def fmt_int(value):
    try:
        return "{:,}".format(int(value))
    except (TypeError, ValueError):
        return "—"


# ---------------------------------------------------------------------------
# 延迟 / 占比
# ---------------------------------------------------------------------------
def fmt_latency(ms):
    """自适应：850 ms / 1.2 s / 3.5 分钟；坏值 → "—"。"""
    try:
        ms = float(ms)
    except (TypeError, ValueError):
        return "—"
    if ms < 0:
        return "—"
    if ms < 1000:
        return "%.0f ms" % ms
    if ms < 60_000:
        return "%.1f s" % (ms / 1000.0)
    return _("%.1f min") % (ms / 60_000.0)


def fmt_pct1(fraction):
    """0..1 分数 → "12.3%"（一位小数）。"""
    try:
        return "%.1f%%" % (float(fraction) * 100.0)
    except (TypeError, ValueError):
        return "—"


# ---------------------------------------------------------------------------
# 相对时间
# ---------------------------------------------------------------------------
def fmt_rel_time(ts, now=None):
    """epoch 秒 → 刚刚 / N 分钟前 / N 小时前 / 昨天 / N 天前。"""
    try:
        ts = float(ts)
    except (TypeError, ValueError):
        return "—"
    if now is None:
        now = time.time()
    delta = now - ts
    if delta < 0:
        delta = 0.0
    if delta < 60:
        return _("just now")
    if delta < 3600:
        return _("%d min ago") % int(delta // 60)
    if delta < 86400:
        return _("%d h ago") % int(delta // 3600)
    if delta < 2 * 86400:
        return _("yesterday")
    return _("%d d ago") % int(delta // 86400)


def fmt_clock_time(ts, now=None):
    """epoch 秒 → 本地绝对时刻 "14:00:05"；与 now 不在同一本地日期时
    带上日期 "10-28 14:00:05"。坏值 → "—"。
    """
    try:
        ts = float(ts)
    except (TypeError, ValueError):
        return "—"
    now = time.time() if now is None else now
    stamp = time.strftime("%Y-%m-%d %H:%M:%S", time.localtime(ts))
    today = time.strftime("%Y-%m-%d ", time.localtime(now))
    return stamp[len(today):] if stamp.startswith(today) else stamp[5:]


# ---------------------------------------------------------------------------
# 图表时间轴
# ---------------------------------------------------------------------------
def bucket_key(label, bucket_kind="hour"):
    """直方图 label → 时间轴键：小时桶原样（UTC 整点 RFC3339），日桶取日期。"""
    text = str(label)
    return text[:10] if bucket_kind == "day" else text


def bucket_axis(bucket_kind, count, now=None, labels=()):
    """固定时间轴：count 个连续桶的键（升序，格式见 bucket_key）。

    * ``hour``：以 now 所在整点结尾的 count 个小时桶；
    * ``day``：以本地今日结尾的 count 个日桶。
    ``labels`` 传后端已返回的桶标签：比轴尾更新的桶追加到轴尾。守护进程
    按 UTC 日分桶，西半球时区傍晚就进入次 UTC 日，不追加会丢这部分数据。
    """
    now = time.time() if now is None else now
    if bucket_kind == "day":
        today = datetime.fromtimestamp(now).date()
        axis = ["%s" % (today - timedelta(days=back))
                for back in range(count - 1, -1, -1)]
    else:
        hour = int(now // 3600) * 3600
        axis = [time.strftime("%Y-%m-%dT%H:00:00Z",
                              time.gmtime(hour - back * 3600))
                for back in range(count - 1, -1, -1)]
    for key in sorted({bucket_key(label, bucket_kind) for label in labels}):
        if key > axis[-1]:
            axis.append(key)
    return axis


def fmt_bucket_label(label, bucket_kind="hour"):
    """时间轴键 → 短标签：小时桶为本地时刻 "22:00"（键是 UTC 整点，换算到
    本地），日桶为日期 "10-28"。不是该形状的键原样返回。
    """
    text = bucket_key(label, bucket_kind)
    if bucket_kind == "day":
        try:
            _year, month, day = text.split("-")
        except ValueError:
            return text
        return "%s-%s" % (month.lstrip("0"), day.lstrip("0"))
    try:
        stamp = datetime.fromisoformat(text.replace("Z", "+00:00"))
    except ValueError:
        return text
    return stamp.astimezone().strftime("%H:%M")


# ---------------------------------------------------------------------------
# 环比角标
# ---------------------------------------------------------------------------
def fmt_delta(current, previous):
    """环比 → "↑ +10.0%" / "↓ -3.2%" / _("new") / None（无可比）。

    颜色语义（升=好还是升=坏）由调用者按指标决定：
    ``css = "success" if text.startswith("↑") == up_is_good else "error"``；
    "new"（前窗口无数据）为中性角标，不带涨跌色。
    """
    try:
        cur = float(current)
        prev = float(previous)
    except (TypeError, ValueError):
        return None
    if prev < 0 or cur < 0:
        return None
    if prev == 0:
        return _("new") if cur > 0 else None
    pct = (cur - prev) / prev * 100.0
    arrow = "↑" if pct >= 0 else "↓"
    return "%s %+.1f%%" % (arrow, pct)
