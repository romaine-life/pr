// Handing a PR over (ready.go), the write side of status.
#include "internal.h"

#include <retry.h>

// A branch update is given 30 looks at the head, 3 s apart, to move it.
static const struct retry_plan pr_move_plan = {
    .what = STR("the branch update"), .tries = 30, .first_pause_ms = 3000, .steady = true};

struct pr_head_move {
    const struct pr_ref *r;
    str before;
    struct buf sha;
};

// One look at the head: done once Forgejo gives one other than before. Forgejo moves it on its
// own time and tells nobody, so a read that fails is tried again like one that hasn't moved.
static enum retry_try pr_head_moved(void *context, uint32_t attempt, struct error *err) {
    (void)attempt;
    struct pr_head_move *m = context;
    buf_clear(&m->sha);
    struct pr_error why;
    if (pr_head_sha(m->r, &m->sha, &why) != status_ok) {
        *err = why.text;
        return retry_again;
    }
    if (str_eq(buf_str(&m->sha), m->before)) {
        error_set(err, "the head is still %.*s", (int)m->before.len, m->before.ptr);
        return retry_again;
    }
    return retry_done;
}

void pr_wait_for_head_to_move(const struct pr_ref *r, str before) {
    struct pr_head_move m = {.r = r, .before = before};
    buf_init(&m.sha, alloc_heap());
    // Not moving in time is no failure: the caller reads the PR as it is.
    struct error ignored;
    (void)retry_run(&pr_move_plan, nullptr, pr_head_moved, &m, &ignored);
    buf_drop(&m.sha);
}

enum status pr_check_local(str local_dir, str head, struct pr_error *err) {
    struct buf why;
    buf_init(&why, alloc_heap());
    enum status s = status_ok;
    int64_t ahead = 0;
    if (pr_git_fetch(local_dir, head, &why) != status_ok) {
        pr_fail(err, pr_other, "git fetch in %.*s: %.*s", (int)local_dir.len, local_dir.ptr, (int)why.len, why.ptr);
        s = status_failed;
    } else if (pr_git_ahead(local_dir, head, &ahead, &why) != status_ok) {
        pr_fail(err, pr_other, "git rev-list in %.*s: %.*s", (int)local_dir.len, local_dir.ptr, (int)why.len,
                why.ptr);
        s = status_failed;
    } else if (ahead != 0) {
        pr_fail(err, pr_other, "%.*s has %lld commit(s) not on origin/%.*s; push first", (int)local_dir.len,
                local_dir.ptr, (long long)ahead, (int)head.len, head.ptr);
        s = status_failed;
    }
    buf_drop(&why);
    return s;
}

enum status pr_ready(const struct pr_ref *r, const struct pr_ready_options *opt, struct pr_out w,
                     struct pr_error *err) {
    struct forgejo_client *c = nullptr;
    if (pr_client(&c, err) != status_ok) {
        return status_failed;
    }
    enum status s = pr_ready_on(c, r, opt, w, pr_hand_over, err);
    forgejo_client_free(c);
    return s;
}
