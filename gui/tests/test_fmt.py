#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""fmt.py 格式化工具单测（纯逻辑，无 GTK）。

本地时间相关断言（fmt_bucket_label/fmt_clock_time/bucket_axis）统一把 TZ
钉在 Asia/Shanghai（UTC+8）：UTC 标签换算到本地 +8h，且本地日期与 UTC
日期在固定时刻上重合，任意宿主时区下结果一致。
"""

import os
import sys
import time
import unittest

sys.path.insert(0, os.path.join(
    os.path.dirname(os.path.dirname(os.path.abspath(__file__))), "src"))

import i18n  # noqa: E402
from fmt import (fmt_tokens, fmt_cost, fmt_latency, fmt_rel_time,  # noqa: E402
                 fmt_pct1, fmt_int, fmt_delta, fmt_bucket_label,
                 fmt_clock_time, bucket_key, bucket_axis)

# 2026-10-26T07:33:20Z（UTC 正午后）；Asia/Shanghai 本地 15:33:20，同日
FIXED_NOW = 1_793_000_000.0


class TZPinnedTest(unittest.TestCase):
    """把宿主时区钉在 Asia/Shanghai 的用例基类。"""

    TZ = "Asia/Shanghai"

    @classmethod
    def setUpClass(cls):
        cls._old_tz = os.environ.get("TZ")
        os.environ["TZ"] = cls.TZ
        time.tzset()

    @classmethod
    def tearDownClass(cls):
        if cls._old_tz is None:
            os.environ.pop("TZ", None)
        else:
            os.environ["TZ"] = cls._old_tz
        time.tzset()


class FmtTokensTest(unittest.TestCase):
    def test_plain_and_units(self):
        self.assertEqual(fmt_tokens(0), "0")
        self.assertEqual(fmt_tokens(940), "940")
        self.assertEqual(fmt_tokens(1_200), "1.2K")
        self.assertEqual(fmt_tokens(3_400_000), "3.4M")
        self.assertEqual(fmt_tokens(1_100_000_000), "1.1G")

    def test_bad(self):
        self.assertEqual(fmt_tokens(None), "—")
        self.assertEqual(fmt_tokens("x"), "—")
        self.assertEqual(fmt_tokens(-5), "—")


class FmtCostTest(unittest.TestCase):
    def test_three_decimals(self):
        self.assertEqual(fmt_cost(0.004), "$0.004")
        self.assertEqual(fmt_cost(1.2355), "$1.236")   # 进位
        self.assertEqual(fmt_cost(0), "$0.000")

    def test_none_and_bad(self):
        self.assertEqual(fmt_cost(None), "—")
        self.assertEqual(fmt_cost("abc"), "—")


class FmtLatencyTest(unittest.TestCase):
    def tearDown(self):
        i18n.set_locale(None)

    def test_adaptive_units(self):
        self.assertEqual(fmt_latency(850), "850 ms")
        self.assertEqual(fmt_latency(1_200), "1.2 s")
        # 分钟单位随界面语言（msgid "%.1f min"）
        i18n.set_locale("zh_CN")
        self.assertEqual(fmt_latency(90_000), "1.5 分钟")
        i18n.set_locale("en")
        self.assertEqual(fmt_latency(90_000), "1.5 min")

    def test_bad(self):
        self.assertEqual(fmt_latency(None), "—")
        self.assertEqual(fmt_latency(-1), "—")


class FmtRelTimeTest(unittest.TestCase):
    NOW = 1_793_000_000.0

    def tearDown(self):
        i18n.set_locale(None)

    def test_buckets_zh(self):
        i18n.set_locale("zh_CN")
        self.assertEqual(fmt_rel_time(self.NOW - 30, self.NOW), "刚刚")
        self.assertEqual(fmt_rel_time(self.NOW - 5 * 60, self.NOW), "5 分钟前")
        self.assertEqual(fmt_rel_time(self.NOW - 3 * 3600, self.NOW), "3 小时前")
        self.assertEqual(fmt_rel_time(self.NOW - 30 * 3600, self.NOW), "昨天")
        self.assertEqual(fmt_rel_time(self.NOW - 8 * 86400, self.NOW), "8 天前")

    def test_buckets_en(self):
        i18n.set_locale("en")
        self.assertEqual(fmt_rel_time(self.NOW - 30, self.NOW), "just now")
        self.assertEqual(fmt_rel_time(self.NOW - 5 * 60, self.NOW), "5 min ago")
        self.assertEqual(fmt_rel_time(self.NOW - 3 * 3600, self.NOW), "3 h ago")
        self.assertEqual(fmt_rel_time(self.NOW - 30 * 3600, self.NOW),
                         "yesterday")
        self.assertEqual(fmt_rel_time(self.NOW - 8 * 86400, self.NOW),
                         "8 d ago")

    def test_bad(self):
        self.assertEqual(fmt_rel_time(None, self.NOW), "—")


class FmtPctTest(unittest.TestCase):
    def test_fraction_to_percent_1dp(self):
        self.assertEqual(fmt_pct1(0.123), "12.3%")
        self.assertEqual(fmt_pct1(0), "0.0%")
        self.assertEqual(fmt_pct1(1), "100.0%")
        self.assertEqual(fmt_pct1("bad"), "—")


class FmtIntTest(unittest.TestCase):
    def test_thousands(self):
        self.assertEqual(fmt_int(1234), "1,234")
        self.assertEqual(fmt_int(None), "—")


class FmtDeltaTest(unittest.TestCase):
    def tearDown(self):
        i18n.set_locale(None)

    def test_no_baseline(self):
        self.assertIsNone(fmt_delta(0, 0))
        # "新" 徽标走翻译表：zh_CN 下是中文，英文回落 msgid 本身
        i18n.set_locale("zh_CN")
        self.assertEqual(fmt_delta(5, 0), "新")
        i18n.set_locale("en")
        self.assertEqual(fmt_delta(5, 0), "new")

    def test_up_down(self):
        text = fmt_delta(110, 100)
        self.assertTrue(text.startswith("↑"))
        self.assertIn("+10.0%", text)
        text = fmt_delta(90, 100)
        self.assertTrue(text.startswith("↓"))
        self.assertIn("-10.0%", text)

    def test_bad(self):
        self.assertIsNone(fmt_delta(None, 5))
        self.assertIsNone(fmt_delta(5, -1))


class FmtBucketLabelTest(TZPinnedTest):
    """小时桶标签换算到本地时刻，日桶标签直接取日期。"""

    def test_hour_label_local(self):
        self.assertEqual(fmt_bucket_label("2026-10-28T14:00:00Z", "hour"),
                         "22:00")          # UTC 14:00 → 本地 +8
        self.assertEqual(fmt_bucket_label("2026-10-28T16:00:00Z", "hour"),
                         "00:00")

    def test_day_label(self):
        self.assertEqual(fmt_bucket_label("2026-10-28T00:00:00Z", "day"),
                         "10-28")
        self.assertEqual(fmt_bucket_label("2026-10-05T00:00:00Z", "day"),
                         "10-5")

    def test_bad(self):
        self.assertEqual(fmt_bucket_label("oops", "hour"), "oops")
        self.assertEqual(fmt_bucket_label("oops", "day"), "oops")


class FmtClockTimeTest(TZPinnedTest):
    def test_same_day(self):
        self.assertEqual(fmt_clock_time(FIXED_NOW, FIXED_NOW), "15:33:20")
        self.assertEqual(fmt_clock_time(FIXED_NOW - 3600, FIXED_NOW),
                         "14:33:20")

    def test_other_day_carries_date(self):
        self.assertEqual(fmt_clock_time(FIXED_NOW - 2 * 86400, FIXED_NOW),
                         "10-24 15:33:20")

    def test_bad(self):
        self.assertEqual(fmt_clock_time(None, FIXED_NOW), "—")

    def test_default_now(self):
        self.assertEqual(fmt_clock_time(time.time()),
                         time.strftime("%H:%M:%S"))


class BucketKeyTest(unittest.TestCase):
    def test_hour_passthrough(self):
        self.assertEqual(bucket_key("2026-10-26T07:00:00Z", "hour"),
                         "2026-10-26T07:00:00Z")

    def test_day_takes_date(self):
        self.assertEqual(bucket_key("2026-10-26T00:00:00Z", "day"),
                         "2026-10-26")


class BucketAxisTest(TZPinnedTest):
    def test_hour_axis_spans_window(self):
        axis = bucket_axis("hour", 24, now=FIXED_NOW)
        self.assertEqual(len(axis), 24)
        self.assertEqual(axis[-1], "2026-10-26T07:00:00Z")
        self.assertEqual(axis[-2], "2026-10-26T06:00:00Z")
        self.assertEqual(axis[0], "2026-10-25T08:00:00Z")

    def test_day_axis_is_local_days_ending_today(self):
        axis = bucket_axis("day", 7, now=FIXED_NOW)
        self.assertEqual(len(axis), 7)
        self.assertEqual(axis[-1], "2026-10-26")     # FIXED_NOW 的本地日期
        self.assertEqual(axis[0], "2026-10-20")
        self.assertEqual(list(axis), sorted(axis))

    def test_appends_buckets_beyond_axis(self):
        # UTC 日桶晚于本地日（西半球时区傍晚进入次 UTC 日）→ 追加到轴尾
        axis = bucket_axis("day", 7, now=FIXED_NOW,
                           labels=("2026-10-27T00:00:00Z",))
        self.assertEqual(len(axis), 8)
        self.assertEqual(axis[-1], "2026-10-27")
        # 小时桶同理
        axis = bucket_axis("hour", 24, now=FIXED_NOW,
                           labels=("2026-10-26T08:00:00Z",))
        self.assertEqual(len(axis), 25)
        self.assertEqual(axis[-1], "2026-10-26T08:00:00Z")

    def test_labels_inside_axis_do_not_extend(self):
        axis = bucket_axis("hour", 24, now=FIXED_NOW,
                           labels=("2026-10-26T06:00:00Z",
                                   "2026-10-26T06:00:00Z"))
        self.assertEqual(len(axis), 24)


if __name__ == "__main__":
    unittest.main()
