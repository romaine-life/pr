// One fixed read of a PR (status.go): the ready block every read ends with, and the helpers its
// lines share.
#include "internal.h"

enum status pr_status(const struct pr_ref *r, str local_dir, struct pr_out w, struct pr_error *err) {
    struct pr_ci_result ci;
    return pr_forgejo_read(r, local_dir, w, &ci, err);
}

enum status pr_status_on(struct forgejo_client *c, const struct pr_ref *r, str local_dir, struct pr_out w,
                         struct pr_error *err) {
    struct pr_ci_result ci;
    return pr_forgejo_read_on(c, r, local_dir, w, &ci, err);
}

str pr_draft_detail(int64_t checks) {
    if (checks == 0) {
        return STR("no checks, still draft");
    }
    return STR("checks green, still draft");
}

void pr_ready_block(struct pr_out w, str base, str behind, str head, str local_dir, int64_t checks, int64_t failing,
                    int64_t pending, int64_t neutral, int64_t scanners, int64_t scan_bad) {
    struct buf local_line;
    struct buf scan_line;
    struct buf ci_line;
    buf_init(&local_line, alloc_heap());
    buf_init(&scan_line, alloc_heap());
    buf_init(&ci_line, alloc_heap());
    if (local_dir.len == 0) {
        buf_put(&local_line, STR("unchecked   # pass --local <checkout>"));
    } else {
        int64_t ahead = 0;
        struct buf why;
        buf_init(&why, alloc_heap());
        if (pr_git_ahead(local_dir, head, &ahead, &why) == status_ok) {
            buf_format(&local_line, "%s   # %lld local commit(s) not on origin/%.*s", ahead == 0 ? "true" : "false",
                       (long long)ahead, (int)head.len, head.ptr);
        } else {
            buf_format(&local_line, "unchecked   # no origin/%.*s in %.*s", (int)head.len, head.ptr,
                       (int)local_dir.len, local_dir.ptr);
        }
        buf_drop(&why);
    }
    if (scanners > 0) {
        buf_format(&scan_line, "%s   # %lld scanner check(s), %lld not passing", scan_bad == 0 ? "true" : "false",
                   (long long)scanners, (long long)scan_bad);
    } else {
        buf_put(&scan_line, STR("n/a   # no security scanner ran on this head"));
    }
    if (checks == 0) {
        buf_put(&ci_line, STR("n/a   # no check reported on this head"));
    } else {
        buf_format(&ci_line, "%s   # failing=%lld pending=%lld neutral=%lld",
                   failing == 0 && pending == 0 ? "true" : "false", (long long)failing, (long long)pending,
                   (long long)neutral);
    }
    pr_say(w, "\n```yaml\n");
    pr_say(w, "up to date with %.*s: %s   # behind_by=%.*s\n", (int)base.len, base.ptr,
           str_eq(behind, STR("0")) ? "true" : "false", (int)behind.len, behind.ptr);
    pr_say(w, "all CI passes: %.*s\n", (int)ci_line.len, ci_line.ptr);
    pr_say(w, "no local commits absent from remote: %.*s\n", (int)local_line.len, local_line.ptr);
    pr_say(w, "security scans clean: %.*s\n", (int)scan_line.len, scan_line.ptr);
    pr_say(w, "```\n");
    buf_drop(&ci_line);
    buf_drop(&scan_line);
    buf_drop(&local_line);
}

void pr_first_line(str body, struct buf *out) {
    str line = body;
    str rest;
    pr_cut(body, STR("\n"), &line, &rest);
    // 100 characters: UTF-8's lead bytes counted.
    size_t chars = 0;
    size_t i = 0;
    for (; i < line.len; i++) {
        if (((unsigned char)line.ptr[i] & 0xC0) != 0x80) {
            if (chars == 100) {
                break;
            }
            chars++;
        }
    }
    buf_put(out, str_slice(line, 0, i));
}

void pr_clock(str stamp, struct buf *out) {
    struct forgejo_moment m;
    if (!forgejo_parse_rfc3339(stamp, &m)) {
        buf_put(out, stamp);
        return;
    }
    pr_clock_hm(pr_unix(stamp), out);
}
