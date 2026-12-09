// Runs strip-owner already knows of (known.go).
#include "internal.h"

#include <stdatomic.h>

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
