// The Go's string and time helpers the crate kept (gore.rs), in C's terms.
#include "internal.h"

struct buf pr_buf_of(str s) {
    struct buf b;
    buf_init(&b, alloc_heap());
    buf_put(&b, s);
    return b;
}

void pr_buf_set(struct buf *b, str s) {
    if (b->a == nullptr) {
        buf_init(b, alloc_heap());
    }
    buf_clear(b);
    buf_put(b, s);
}

static bool pr_space(char c) {
    return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f';
}

str pr_trim(str s) {
    size_t start = 0;
    size_t end = s.len;
    while (start < end && pr_space(s.ptr[start])) {
        start++;
    }
    while (end > start && pr_space(s.ptr[end - 1])) {
        end--;
    }
    return str_slice(s, start, end - start);
}

bool pr_cut(str s, str sep, str *before, str *after) {
    size_t at = str_find(s, sep);
    if (at == s.len && !(sep.len == 0)) {
        *before = s;
        *after = STR("");
        return false;
    }
    *before = str_slice(s, 0, at);
    *after = str_slice(s, at + sep.len, s.len);
    return true;
}

bool pr_contains(str s, str needle) {
    return str_find(s, needle) < s.len || needle.len == 0;
}

bool pr_strip_prefix(str s, str prefix, str *rest) {
    if (!str_starts_with(s, prefix)) {
        *rest = s;
        return false;
    }
    *rest = str_slice(s, prefix.len, s.len);
    return true;
}

bool pr_strip_suffix(str s, str suffix, str *rest) {
    if (!str_ends_with(s, suffix)) {
        *rest = s;
        return false;
    }
    *rest = str_slice(s, 0, s.len - suffix.len);
    return true;
}

void pr_lower(str s, struct buf *out) {
    for (size_t i = 0; i < s.len; i++) {
        char c = s.ptr[i];
        buf_put_byte(out, c >= 'A' && c <= 'Z' ? (char)(c - 'A' + 'a') : c);
    }
}

str pr_path_base(str p) {
    if (p.len == 0) {
        return STR(".");
    }
    while (p.len > 0 && p.ptr[p.len - 1] == '/') {
        p = str_slice(p, 0, p.len - 1);
    }
    if (p.len == 0) {
        return STR("/");
    }
    size_t i = p.len;
    while (i > 0 && p.ptr[i - 1] != '/') {
        i--;
    }
    return str_slice(p, i, p.len);
}

bool pr_digits(str s) {
    if (s.len == 0) {
        return false;
    }
    for (size_t i = 0; i < s.len; i++) {
        if (s.ptr[i] < '0' || s.ptr[i] > '9') {
            return false;
        }
    }
    return true;
}

int64_t pr_atoi(str s) {
    bool negative = false;
    str d = s;
    if (d.len > 0 && (d.ptr[0] == '+' || d.ptr[0] == '-')) {
        negative = d.ptr[0] == '-';
        d = str_slice(d, 1, d.len);
    }
    if (!pr_digits(d)) {
        return 0;
    }
    uint64_t n = 0;
    uint64_t limit = negative ? (uint64_t)INT64_MAX + 1 : (uint64_t)INT64_MAX;
    for (size_t i = 0; i < d.len; i++) {
        uint64_t digit = (uint64_t)(d.ptr[i] - '0');
        if (n > (limit - digit) / 10) {
            return negative ? INT64_MIN : INT64_MAX;
        }
        n = n * 10 + digit;
    }
    if (negative) {
        return n == (uint64_t)INT64_MAX + 1 ? INT64_MIN : -(int64_t)n;
    }
    return (int64_t)n;
}

int64_t pr_unix(str stamp) {
    struct forgejo_moment m;
    if (!forgejo_parse_rfc3339(stamp, &m)) {
        return 0;
    }
    return m.secs;
}

int64_t pr_now_unix(void) {
    int64_t ms = platform_unix_ms();
    return ms >= 0 ? ms / 1000 : -((-ms + 999) / 1000);
}

// Seconds into the day of a Unix time in the PC's zone.
static int64_t pr_local_day_seconds(int64_t unix_secs) {
    int64_t local = unix_secs + platform_utc_offset(unix_secs);
    int64_t s = local % 86400;
    return s < 0 ? s + 86400 : s;
}

void pr_now_clock(struct buf *out) {
    int64_t s = pr_local_day_seconds(pr_now_unix());
    buf_format(out, "%02lld:%02lld:%02lld", (long long)(s / 3600), (long long)(s / 60 % 60), (long long)(s % 60));
}

void pr_clock_hm(int64_t unix_secs, struct buf *out) {
    int64_t s = pr_local_day_seconds(unix_secs);
    buf_format(out, "%02lld:%02lld", (long long)(s / 3600), (long long)(s / 60 % 60));
}
