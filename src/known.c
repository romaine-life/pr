// Runs strip-owner already knows of (known.go).
#include "internal.h"

#include <stdatomic.h>
#include <string.h>

struct pr_known {
    pr_known_run_fn *f;
    void *context;
};

static _Atomic(struct pr_known *) pr_known_run;

void pr_set_known_run(pr_known_run_fn *f, void *context) {
    struct pr_known *k = nullptr;
    if (f != nullptr) {
        // Kept for the process's life: strip-owner sets it once, and a reader may still hold the
        // one before.
        k = ALLOC(alloc_process(), struct pr_known, 1);
        *k = (struct pr_known){.f = f, .context = context};
    }
    atomic_store(&pr_known_run, k);
}

enum status pr_lookup_run(struct forgejo_client *c, str repo, int64_t number, struct forgejo_run *out,
                          struct pr_error *err) {
    struct pr_known *k = atomic_load(&pr_known_run);
    if (k != nullptr && k->f(k->context, repo, number, out)) {
        return status_ok;
    }
    struct forgejo_error ferr;
    if (forgejo_run(c, repo, number, out, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        return status_failed;
    }
    return status_ok;
}

// The pull request each run was for (MQ-69), the last PR_RUN_PRS asked, the oldest replaced first.
enum : size_t { PR_RUN_PRS = 256, PR_RUN_PR_REPO = 160 };
struct pr_run_pr_seen {
    char repo[PR_RUN_PR_REPO];
    size_t repo_len;
    int64_t run;
    int64_t pr;
};
static struct pr_run_pr_seen pr_run_prs[PR_RUN_PRS];
static size_t pr_run_prs_next;
static atomic_flag pr_run_prs_busy = ATOMIC_FLAG_INIT;

static void pr_run_prs_take(void) {
    while (atomic_flag_test_and_set_explicit(&pr_run_prs_busy, memory_order_acquire)) {
    }
}

static void pr_run_prs_give(void) {
    atomic_flag_clear_explicit(&pr_run_prs_busy, memory_order_release);
}

enum status pr_run_pr(struct forgejo_client *c, str repo, int64_t number, int64_t *pr, struct pr_error *err) {
    *pr = 0;
    bool keep = number != 0 && repo.len <= PR_RUN_PR_REPO;
    if (keep) {
        bool seen = false;
        pr_run_prs_take();
        for (size_t i = 0; i < PR_RUN_PRS && !seen; i++) {
            const struct pr_run_pr_seen *e = &pr_run_prs[i];
            if (e->run == number && e->repo_len == repo.len && memcmp(e->repo, repo.ptr, repo.len) == 0) {
                *pr = e->pr;
                seen = true;
            }
        }
        pr_run_prs_give();
        if (seen) {
            return status_ok;
        }
    }
    struct forgejo_run r = {0};
    struct forgejo_error ferr;
    if (forgejo_run(c, repo, number, &r, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        decl_drop(&forgejo_run_decl, &r);
        return status_failed;
    }
    bool found = r.id != 0;
    if (found) {
        *pr = -1;
        str ref = buf_str(&r.ref);
        if (str_eq(buf_str(&r.event), STR("pull_request")) && ref.len > 1 && ref.ptr[0] == '#') {
            int64_t n = 0;
            bool digits = ref.len <= 19;
            for (size_t i = 1; i < ref.len && digits; i++) {
                digits = ref.ptr[i] >= '0' && ref.ptr[i] <= '9';
                n = n * 10 + (ref.ptr[i] - '0');
            }
            if (digits && n > 0) {
                *pr = n;
            }
        }
    }
    decl_drop(&forgejo_run_decl, &r);
    if (found && keep) {
        pr_run_prs_take();
        struct pr_run_pr_seen *e = &pr_run_prs[pr_run_prs_next++ % PR_RUN_PRS];
        memcpy(e->repo, repo.ptr, repo.len);
        e->repo_len = repo.len;
        e->run = number;
        e->pr = *pr;
        pr_run_prs_give();
    }
    return status_ok;
}
