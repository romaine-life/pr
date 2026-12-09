// golang.org/x/mod/semver's IsValid and Compare (v0.42.0, the version pr's Go takes), as
// deliver.go compares module versions: step for step, over bytes.
#include "internal.h"

struct pr_semver {
    str major;
    str minor;
    str patch;
    str prerelease;
};

static bool pr_is_digit(char c) {
    return c >= '0' && c <= '9';
}

static bool pr_semver_int(str v, str *got, str *rest) {
    if (v.len == 0 || !pr_is_digit(v.ptr[0])) {
        return false;
    }
    size_t i = 1;
    while (i < v.len && pr_is_digit(v.ptr[i])) {
        i++;
    }
    if (v.ptr[0] == '0' && i != 1) {
        return false;
    }
    *got = str_slice(v, 0, i);
    *rest = str_slice(v, i, v.len);
    return true;
}

static bool pr_ident_char(char c) {
    return pr_is_digit(c) || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '-';
}

static bool pr_bad_num(str v) {
    size_t i = 0;
    while (i < v.len && pr_is_digit(v.ptr[i])) {
        i++;
    }
    return i == v.len && i > 1 && v.ptr[0] == '0';
}

static bool pr_is_num(str v) {
    for (size_t i = 0; i < v.len; i++) {
        if (!pr_is_digit(v.ptr[i])) {
            return false;
        }
    }
    return true;
}

// A prerelease ("-rc.1") or a build ("+meta"): idents split by dots, a prerelease's numbers
// without a leading zero.
static bool pr_semver_tail(str v, char lead, str *got, str *rest) {
    if (v.len == 0 || v.ptr[0] != lead) {
        return false;
    }
    size_t i = 1;
    size_t start = 1;
    while (i < v.len && (lead != '-' || v.ptr[i] != '+')) {
        if (!pr_ident_char(v.ptr[i]) && v.ptr[i] != '.') {
            return false;
        }
        if (v.ptr[i] == '.') {
            if (start == i || (lead == '-' && pr_bad_num(str_slice(v, start, i - start)))) {
                return false;
            }
            start = i + 1;
        }
        i++;
    }
    if (start == i || (lead == '-' && pr_bad_num(str_slice(v, start, i - start)))) {
        return false;
    }
    *got = str_slice(v, 0, i);
    *rest = str_slice(v, i, v.len);
    return true;
}

static bool pr_semver_parse(str v, struct pr_semver *p) {
    *p = (struct pr_semver){0};
    if (v.len == 0 || v.ptr[0] != 'v') {
        return false;
    }
    if (!pr_semver_int(str_slice(v, 1, v.len), &p->major, &v)) {
        return false;
    }
    if (v.len == 0) {
        p->minor = STR("0");
        p->patch = STR("0");
        return true;
    }
    if (v.ptr[0] != '.' || !pr_semver_int(str_slice(v, 1, v.len), &p->minor, &v)) {
        return false;
    }
    if (v.len == 0) {
        p->patch = STR("0");
        return true;
    }
    if (v.ptr[0] != '.' || !pr_semver_int(str_slice(v, 1, v.len), &p->patch, &v)) {
        return false;
    }
    if (v.len > 0 && v.ptr[0] == '-' && !pr_semver_tail(v, '-', &p->prerelease, &v)) {
        return false;
    }
    str build;
    if (v.len > 0 && v.ptr[0] == '+' && !pr_semver_tail(v, '+', &build, &v)) {
        return false;
    }
    return v.len == 0;
}

static int pr_bytes_cmp(str x, str y) {
    size_t n = x.len < y.len ? x.len : y.len;
    for (size_t i = 0; i < n; i++) {
        if (x.ptr[i] != y.ptr[i]) {
            return (unsigned char)x.ptr[i] < (unsigned char)y.ptr[i] ? -1 : 1;
        }
    }
    return (x.len > y.len) - (x.len < y.len);
}

static int pr_semver_int_cmp(str x, str y) {
    if (str_eq(x, y)) {
        return 0;
    }
    if (x.len != y.len) {
        return x.len < y.len ? -1 : 1;
    }
    return pr_bytes_cmp(x, y);
}

static str pr_next_ident(str x, str *rest) {
    size_t i = 0;
    while (i < x.len && x.ptr[i] != '.') {
        i++;
    }
    *rest = str_slice(x, i, x.len);
    return str_slice(x, 0, i);
}

static int pr_prerelease_cmp(str x, str y) {
    if (str_eq(x, y)) {
        return 0;
    }
    if (x.len == 0) {
        return 1;
    }
    if (y.len == 0) {
        return -1;
    }
    while (x.len > 0 && y.len > 0) {
        str rx;
        str ry;
        str dx = pr_next_ident(str_slice(x, 1, x.len), &rx);
        str dy = pr_next_ident(str_slice(y, 1, y.len), &ry);
        x = rx;
        y = ry;
        if (!str_eq(dx, dy)) {
            bool ix = pr_is_num(dx);
            bool iy = pr_is_num(dy);
            if (ix != iy) {
                return ix ? -1 : 1;
            }
            if (ix && dx.len != dy.len) {
                return dx.len < dy.len ? -1 : 1;
            }
            return pr_bytes_cmp(dx, dy);
        }
    }
    return x.len == 0 ? -1 : 1;
}

bool pr_semver_valid(str v) {
    struct pr_semver p;
    return pr_semver_parse(v, &p);
}

int pr_semver_compare(str v, str w) {
    struct pr_semver pv;
    struct pr_semver pw;
    bool okv = pr_semver_parse(v, &pv);
    bool okw = pr_semver_parse(w, &pw);
    if (!okv || !okw) {
        return okv == okw ? 0 : (okv ? 1 : -1);
    }
    int c = pr_semver_int_cmp(pv.major, pw.major);
    if (c == 0) {
        c = pr_semver_int_cmp(pv.minor, pw.minor);
    }
    if (c == 0) {
        c = pr_semver_int_cmp(pv.patch, pw.patch);
    }
    if (c == 0) {
        c = pr_prerelease_cmp(pv.prerelease, pw.prerelease);
    }
    return c;
}
