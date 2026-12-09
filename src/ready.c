// Handing a PR over (ready.go), the write side of status.
#include "internal.h"

#include <stdatomic.h>

// How many polls of every_ms a branch update is given to move the head; settable so tests
// needn't wait.
static atomic_uint pr_move_tries = 30;
static atomic_ullong pr_move_every_ms = 3000;

void pr_set_move_pace(unsigned tries, uint64_t every_ms) {
    atomic_store(&pr_move_tries, tries);
    atomic_store(&pr_move_every_ms, every_ms);
}

void pr_wait_for_head_to_move(const struct pr_ref *r, str before) {
    unsigned tries = atomic_load(&pr_move_tries);
    struct buf sha;
    buf_init(&sha, alloc_heap());
    for (unsigned i = 0; i < tries; i++) {
        buf_clear(&sha);
        struct pr_error err;
        if (pr_head_sha(r, &sha, &err) == status_ok && !str_eq(buf_str(&sha), before)) {
            break;
        }
        platform_retry_pause_ms(atomic_load(&pr_move_every_ms));
    }
    buf_drop(&sha);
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
