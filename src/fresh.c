// What a failed read means, and keeping open PRs fresh (fresh.go).
#include "internal.h"

enum pr_failure pr_diagnose(const struct pr_ref *r, const struct pr_error *err) {
    if (pr_error_is_forgejo(err, forgejo_unreachable)) {
        return pr_failure_unreachable;
    }
    if (!pr_error_is_forgejo(err, forgejo_not_found)) {
        return pr_failure_unread;
    }
    struct forgejo_client *c = nullptr;
    struct pr_error ignored;
    if (pr_client(&c, &ignored) != status_ok) {
        return pr_failure_unread;
    }
    enum pr_failure f = pr_confirm_gone(c, r);
    forgejo_client_free(c);
    return f;
}

enum pr_failure pr_confirm_gone(struct forgejo_client *c, const struct pr_ref *r) {
    if (!forgejo_answers(c)) {
        return pr_failure_unreachable;
    }
    struct forgejo_pr p = {0};
    struct forgejo_error ferr;
    enum pr_failure f = pr_failure_unread;
    if (forgejo_pr(c, buf_str(&r->repo), r->number, &p, &ferr) != status_ok) {
        if (ferr.kind == forgejo_not_found) {
            f = pr_failure_gone;
        } else if (ferr.kind == forgejo_unreachable) {
            f = pr_failure_unreachable;
        }
    }
    decl_drop(&forgejo_pr_decl, &p);
    return f;
}

static void pr_discard(void *, str) {}

enum status pr_refresh(const struct pr_ref *r, bool update, struct pr_error *err) {
    struct pr_ci_result ci;
    if (pr_forgejo_read(r, STR(""), (struct pr_out){pr_discard, nullptr}, &ci, err) != status_ok) {
        return status_failed;
    }
    if (update) {
        (void)pr_forgejo_fresh(r, pr_out_stderr());
    }
    return status_ok;
}
