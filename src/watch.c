// Waiting on a PR's CI (watch.go): poll the head's checks until they settle, then one read.
#include "internal.h"

#include <stdatomic.h>

// How long a pause between polls is at most while nothing runs; settable for tests.
static atomic_ullong pr_poll_every = 30000;

uint64_t pr_poll_every_ms(void) {
    return atomic_load(&pr_poll_every);
}

void pr_set_poll_every_ms(uint64_t ms) {
    atomic_store(&pr_poll_every, ms);
}

// How long a head on a repo that runs CI may go with no check reported before the watch calls it
// no CI.
#define PR_NO_CI_GRACE_MS (3ULL * 60 * 1000)

void pr_settle_init(struct pr_settle *s, uint64_t timeout_ms, uint64_t now_ms) {
    *s = (struct pr_settle){.timeout_ms = timeout_ms, .deadline_ms = now_ms + timeout_ms, .since_ms = now_ms,
                            .expected = -1};
    buf_init(&s->sha, alloc_heap());
}

void pr_settle_drop(struct pr_settle *s) {
    buf_drop(&s->sha);
}

// Go's Duration.Round(time.Second).String() of ms.
static void pr_go_round(uint64_t ms, struct buf *out) {
    sproto_go_duration((int64_t)((ms + 500) / 1000) * 1000000000LL, out);
}

bool pr_settle_step(struct pr_settle *s, uint64_t now_ms, const struct pr_head_checks *p, const struct pr_ci *ci,
                    bool *stopped, struct pr_error *err) {
    *stopped = false;
    if (!str_eq(buf_str(&p->sha), buf_str(&s->sha))) {
        pr_buf_set(&s->sha, buf_str(&p->sha));
        s->since_ms = now_ms;
        s->last = -1;
        s->expected = -1;
    }
    uint64_t waited = now_ms > s->since_ms ? now_ms - s->since_ms : 0;
    // A failed check is the answer: the watch doesn't wait on the rest (SES-1011: ix/entry#45's
    // check failed at 09:05:34, and the watch said so at 09:40:47, when the last one ended).
    if (p->failing > 0) {
        return true;
    }
    if (p->busy) {
        s->last = -1;
    } else if (p->total != s->last) {
        s->last = p->total;
    } else if (p->total > 0) {
        return true;
    } else {
        if (s->expected < 0) {
            bool e = false;
            if (pr_ci_expects(ci, buf_str(&p->sha), &e, err) != status_ok) {
                *stopped = true;
                return true;
            }
            s->expected = e ? 1 : 0;
        }
        if (s->expected == 0) {
            return true;
        }
        if (waited >= PR_NO_CI_GRACE_MS) {
            struct buf took;
            buf_init(&took, alloc_heap());
            pr_go_round(waited, &took);
            str sha = pr_short(buf_str(&p->sha));
            str why = pr_ci_why_none(ci, buf_str(&p->sha));
            pr_fail_no_ci(err);
            pr_then(err, " on %.*s after %.*s, though this repo runs CI: %.*s", (int)sha.len, sha.ptr, (int)took.len,
                    took.ptr, (int)why.len, why.ptr);
            buf_drop(&took);
            *stopped = true;
            return true;
        }
    }
    if (now_ms >= s->deadline_ms) {
        str sha = pr_short(buf_str(&p->sha));
        pr_fail(err, pr_other, "timed out after %lldm: %lld check(s) reported on %.*s, not settled",
                (long long)(s->timeout_ms / 60000), (long long)p->total, (int)sha.len, sha.ptr);
        *stopped = true;
        return true;
    }
    return false;
}

enum status pr_verdict(const struct pr_error *stopped, const struct pr_ci_result *ci, struct pr_error *err) {
    if (stopped != nullptr) {
        *err = *stopped;
        return status_failed;
    }
    if (ci->failing > 0 || ci->pending > 0) {
        pr_fail_not_green(err);
        pr_then(err, ": %lld failing, %lld pending", (long long)ci->failing, (long long)ci->pending);
        return status_failed;
    }
    return status_ok;
}

enum status pr_watch(const struct pr_ref *r, str local_dir, uint64_t timeout_ms, struct pr_out w,
                     struct pr_error *err) {
    struct pr_ci ci = {.r = r};
    if (pr_client(&ci.c, err) != status_ok) {
        return status_failed;
    }
    buf_init(&ci.base, alloc_heap());
    struct buf name;
    struct buf stamp;
    struct buf detail;
    buf_init(&name, alloc_heap());
    buf_init(&stamp, alloc_heap());
    buf_init(&detail, alloc_heap());
    pr_ref_text(r, &name);
    struct pr_settle s;
    pr_settle_init(&s, timeout_ms, platform_timer_ms());
    struct pr_error why;
    bool stopped = false;
    for (;;) {
        uint64_t mark = 0;
        if (pr_ci_mark(&ci, &mark, &why) != status_ok) {
            stopped = true;
            break;
        }
        struct pr_head_checks p = {0};
        if (pr_ci_poll(&ci, &p, &why) != status_ok) {
            pr_head_checks_drop(&p);
            stopped = true;
            break;
        }
        str sha = pr_short(buf_str(&p.sha));
        if (!str_eq(buf_str(&p.sha), buf_str(&s.sha))) {
            buf_clear(&detail);
            buf_format(&detail, "head %.*s", (int)sha.len, sha.ptr);
            pr_note(ci.c, r, STR("CI running"), buf_str(&detail), buf_str(&p.title), buf_str(&p.url));
        }
        buf_clear(&stamp);
        pr_now_clock(&stamp);
        pr_say(w, "%.*s %.*s head=%.*s checks=%lld %.*s\n", (int)stamp.len, stamp.ptr, (int)name.len, name.ptr,
               (int)sha.len, sha.ptr, (long long)p.total, (int)p.counts.len, p.counts.ptr);
        bool done = pr_settle_step(&s, platform_timer_ms(), &p, &ci, &stopped, &why);
        if (done && !stopped && p.failing > 0 && p.busy) {
            pr_say(w, "%.*s %.*s failed: %.*s; not waiting on the checks still pending: %.*s\n", (int)stamp.len,
                   stamp.ptr, (int)name.len, name.ptr, (int)p.failed.len, p.failed.ptr, (int)p.waiting.len,
                   p.waiting.ptr);
        }
        bool busy = p.busy;
        pr_head_checks_drop(&p);
        if (done) {
            break;
        }
        if (pr_ci_pause(&ci, mark, busy, s.deadline_ms, &why) != status_ok) {
            stopped = true;
            break;
        }
    }
    struct pr_ci_result result;
    enum status st = pr_forgejo_read(r, local_dir, w, &result, err);
    if (st == status_ok) {
        if (stopped && why.kind == pr_no_ci && result.open) {
            str sha = pr_short(buf_str(&s.sha));
            buf_clear(&detail);
            buf_format(&detail, "no CI reported on %.*s", (int)sha.len, sha.ptr);
            pr_note(ci.c, r, STR("CI failed"), buf_str(&detail), STR(""), STR(""));
        }
        st = pr_verdict(stopped ? &why : nullptr, &result, err);
    }
    pr_settle_drop(&s);
    buf_drop(&detail);
    buf_drop(&stamp);
    buf_drop(&name);
    buf_drop(&ci.base);
    forgejo_client_free(ci.c);
    return st;
}
