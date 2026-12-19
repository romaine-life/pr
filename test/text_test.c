// pr's Go text and times, now read and written through ix/base (base/utf8.h, base/dates.h):
// what they print stays what Go printed.
#include "../src/internal.h"

#include <test_harness.h>

static void quoted(str s, str want) {
    struct buf b;
    buf_init(&b, alloc_heap());
    pr_quote(s, &b);
    EXPECT_STR_EQ(buf_str(&b), want);
    buf_drop(&b);
}

TEST(quote_escapes_what_go_escapes) {
    quoted(STR("a\"b\\c\n"), STR("\"a\\\"b\\\\c\\n\""));
    quoted(STR("caf\xc3\xa9"), STR("\"caf\xc3\xa9\""));
    // A byte that starts nothing is \x, a real U+FFFD stays itself, a format character is \u.
    quoted(STR("a\xff" "b"), STR("\"a\\xffb\""));
    quoted(STR("\xef\xbf\xbd"), STR("\"\xef\xbf\xbd\""));
    quoted(STR("\xe2\x80\x8b"), STR("\"\\u200b\""));
}

TEST(names_and_lines_are_cut_by_runes) {
    struct buf b;
    buf_init(&b, alloc_heap());
    pr_shown_name(STR("build (rust, windows-latest, nightly, with-features-all)"), &b);
    EXPECT_STR_EQ(buf_str(&b), STR("build (rust, windows-latest, nightly, with-feat\xe2\x80\xa6"));
    buf_clear(&b);
    pr_shown_name(STR("\xc3\xa9\xc3\xa9\xc3\xa9"), &b);
    EXPECT_STR_EQ(buf_str(&b), STR("\xc3\xa9\xc3\xa9\xc3\xa9"));
    buf_clear(&b);
    struct buf line;
    buf_init(&line, alloc_heap());
    for (int i = 0; i < 150; i++) {
        buf_put(&line, STR("\xc3\xa9"));
    }
    buf_put(&line, STR("\nsecond"));
    pr_first_line(buf_str(&line), &b);
    EXPECT_EQ(b.len, (size_t)200);
    buf_drop(&line);
    buf_drop(&b);
}

TEST(forgejo_times_read_as_before) {
    bool ok = false;
    EXPECT_EQ(pr_forgejo_time(STR("2026-12-18T01:02:03.5Z"), &ok), (1797555723LL * 1000000000LL) + 500000000LL);
    EXPECT(ok);
    // A log line's stamp: seven digits of fraction.
    EXPECT_EQ(pr_forgejo_time(STR("2026-12-18T01:02:03.1234567-08:00"), &ok),
              (1797584523LL * 1000000000LL) + 123456700LL);
    EXPECT(ok);
    EXPECT_EQ(pr_forgejo_time(STR("0001-01-01T00:00:00Z"), &ok), PR_NO_TIME);
    EXPECT(!ok);
    EXPECT_EQ(pr_forgejo_time(STR(""), &ok), PR_NO_TIME);
    EXPECT(!ok);
    EXPECT_EQ(pr_unix(STR("1970-01-02T00:00:00Z")), 86400);
}

TEST(clocks_agree_in_the_pcs_zone) {
    struct buf hm;
    struct buf wall;
    buf_init(&hm, alloc_heap());
    buf_init(&wall, alloc_heap());
    int64_t at = 1797555723;
    pr_clock_hm(at, &hm);
    pr_wall_clock(at * 1000000000LL, &wall);
    // "HH:MM" and "h:MM:SS AM": the same minute.
    EXPECT_EQ(hm.len, (size_t)5);
    int h24 = ((hm.ptr[0] - '0') * 10) + (hm.ptr[1] - '0');
    int h12 = h24 % 12 == 0 ? 12 : h24 % 12;
    struct buf want;
    buf_init(&want, alloc_heap());
    buf_format(&want, "%d:%c%c:03 %s", h12, hm.ptr[3], hm.ptr[4], h24 < 12 ? "AM" : "PM");
    EXPECT_STR_EQ(buf_str(&wall), buf_str(&want));
    buf_drop(&want);
    buf_drop(&wall);
    buf_drop(&hm);
}

TEST(tables_pad_by_runes) {
    struct buf out;
    buf_init(&out, alloc_heap());
    struct pr_table t;
    pr_table_init(&t);
    pr_table_say(&t, "\xc3\xa9\xc3\xa9\tx\nabc\ty");
    pr_table_flush(&t, pr_out_buf(&out));
    EXPECT_STR_EQ(buf_str(&out), STR("\xc3\xa9\xc3\xa9   x\nabc  y"));
    pr_table_drop(&t);
    buf_drop(&out);
}
