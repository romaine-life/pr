// A PR's checks as the strip shows them, and the stages of its CI and release (checks.go).
#include "internal.h"

// The description Forgejo gives a job's status once the job runs.
#define PR_STARTED_JOB "Has started running"
// How many of a repo's recently closed PRs a backfill reads.
#define PR_BACKFILL_PRS 20

void pr_check_name(str context, struct buf *out) {
    // Go's " \([a-z_]+\)$" taken off: the event a context ends with.
    if (context.len >= 4 && context.ptr[context.len - 1] == ')') {
        size_t i = context.len - 1;
        while (i > 0 && ((context.ptr[i - 1] >= 'a' && context.ptr[i - 1] <= 'z') || context.ptr[i - 1] == '_')) {
            i--;
        }
        if (i < context.len - 1 && i >= 2 && context.ptr[i - 1] == '(' && context.ptr[i - 2] == ' ') {
            buf_put(out, str_slice(context, 0, i - 2));
            return;
        }
    }
    buf_put(out, context);
}

// The digits in s that end at end, as a number, and where they start; false with none.
static bool pr_digits_before(str s, size_t end, size_t *start, int64_t *n) {
    size_t i = end;
    while (i > 0 && s.ptr[i - 1] >= '0' && s.ptr[i - 1] <= '9') {
        i--;
    }
    if (i == end) {
        return false;
    }
    *start = i;
    *n = pr_atoi(str_slice(s, i, end - i));
    return true;
}

int64_t pr_took_seconds(str description) {
    // Go's " in (?:([0-9]+)h)?(?:([0-9]+)m)?([0-9]+)s$", read from the end.
    if (description.len == 0 || description.ptr[description.len - 1] != 's') {
        return 0;
    }
    size_t at = 0;
    int64_t secs = 0;
    int64_t mins = 0;
    int64_t hours = 0;
    if (!pr_digits_before(description, description.len - 1, &at, &secs)) {
        return 0;
    }
    size_t start = 0;
    if (at > 0 && description.ptr[at - 1] == 'm' && pr_digits_before(description, at - 1, &start, &mins)) {
        at = start;
    }
    if (at > 0 && description.ptr[at - 1] == 'h' && pr_digits_before(description, at - 1, &start, &hours)) {
        at = start;
    }
    if (at < 4 || !str_eq(str_slice(description, at - 4, 4), STR(" in "))) {
        return 0;
    }
    // Go's wrapping arithmetic.
    uint64_t total = (uint64_t)hours * 3600U + (uint64_t)mins * 60U + (uint64_t)secs;
    return (int64_t)total;
}

void pr_forgejo_checks(const struct forgejo_status_list *statuses, struct sproto_note *n) {
    for (size_t i = 0; i < statuses->len; i++) {
        const struct forgejo_status *s = &statuses->items[i];
        struct sproto_check *c = DECL_PUSH(n->checks, alloc_heap());
        buf_init(&c->name, alloc_heap());
        buf_init(&c->state, alloc_heap());
        buf_init(&c->url, alloc_heap());
        pr_check_name(buf_str(&s->context), &c->name);
        if (str_starts_with(buf_str(&s->target_url), STR("/"))) {
            buf_put(&c->url, STR("https://" FORGEJO_HOST));
        }
        buf_put(&c->url, buf_str(&s->target_url));
        str status = buf_str(&s->status);
        if (str_eq(status, STR("success"))) {
            buf_put(&c->state, STR(SPROTO_CHECK_PASSED));
            c->took = pr_took_seconds(buf_str(&s->description));
        } else if (str_eq(status, STR("warning"))) {
            buf_put(&c->state, STR(SPROTO_CHECK_WARNING));
            c->took = pr_took_seconds(buf_str(&s->description));
        } else if (str_eq(status, STR("skipped"))) {
            buf_put(&c->state, STR(SPROTO_CHECK_SKIPPED));
        } else if (str_eq(status, STR(PR_ABANDONED))) {
            buf_put(&c->state, STR(SPROTO_CHECK_NEVER_RAN));
        } else if (str_eq(status, STR("pending"))) {
            if (str_eq(buf_str(&s->description), STR(PR_STARTED_JOB))) {
                buf_put(&c->state, STR(SPROTO_CHECK_RUNNING));
                c->started = pr_unix(buf_str(&s->created));
            } else {
                buf_put(&c->state, STR(SPROTO_CHECK_WAITING));
            }
        } else {
            buf_put(&c->state, STR(SPROTO_CHECK_FAILED));
            c->took = pr_took_seconds(buf_str(&s->description));
        }
    }
}

enum status pr_run_span(struct forgejo_client *c, str repo, const struct forgejo_status_list *statuses,
                        int64_t *started, int64_t *stopped, struct pr_error *err) {
    *started = 0;
    *stopped = 0;
    bool over = true;
    int64_t *seen = ALLOC(alloc_heap(), int64_t, statuses->len + 1);
    size_t seen_len = 0;
    enum status st = status_ok;
    for (size_t i = 0; i < statuses->len && st == status_ok; i++) {
        int64_t index = pr_status_run(buf_str(&statuses->items[i].target_url));
        if (index < 0) {
            continue;
        }
        bool again = false;
        for (size_t j = 0; j < seen_len && !again; j++) {
            again = seen[j] == index;
        }
        if (again) {
            continue;
        }
        seen[seen_len++] = index;
        struct forgejo_run run = {0};
        st = pr_lookup_run(c, repo, index, &run, err);
        if (st == status_ok) {
            int64_t t = pr_unix(buf_str(&run.started));
            if (t > 0 && (*started == 0 || t < *started)) {
                *started = t;
            }
            str s = buf_str(&run.status);
            if (str_eq(s, STR("success")) || str_eq(s, STR("failure")) || str_eq(s, STR("cancelled")) ||
                str_eq(s, STR("skipped"))) {
                int64_t end = pr_unix(buf_str(&run.stopped));
                *stopped = end > *stopped ? end : *stopped;
            } else {
                over = false;
            }
        }
        decl_drop(&forgejo_run_decl, &run);
    }
    ALLOC_DROP(alloc_heap(), seen, statuses->len + 1);
    if (!over) {
        *stopped = 0;
    }
    if (st != status_ok) {
        *started = 0;
        *stopped = 0;
    }
    return st;
}

void pr_read_stages(struct forgejo_client *c, str repo, const struct forgejo_pr *p,
                    const struct forgejo_status_list *statuses, struct sproto_note *st) {
    struct pr_error ignored;
    (void)pr_run_span(c, repo, statuses, &st->ci_started, &st->ci_finished, &ignored);
    if (!p->merged || p->merge_commit_sha.len == 0) {
        return;
    }
    pr_merge_stages(c, repo, buf_str(&p->merge_commit_sha), pr_unix(buf_str(&p->merged_at)), st);
}

void pr_merge_stages(struct forgejo_client *c, str repo, str merge, int64_t merged, struct sproto_note *st) {
    pr_buf_set(&st->merge, merge);
    pr_buf_set(&st->release, STR(""));
    struct forgejo_status_list released = {0};
    struct forgejo_status queue = {0};
    bool has_queue = false;
    struct pr_error err;
    if (pr_head_statuses(c, repo, merge, 0, &released, &queue, &has_queue, &err) != status_ok) {
        pr_buf_set(&st->release, STR(SPROTO_CHECK_WAITING));
        return;
    }
    decl_drop(&forgejo_status_decl, &queue);
    int64_t pending = 0;
    int64_t failing = 0;
    int64_t neutral = 0;
    pr_tally(&released, &pending, &failing, &neutral);
    if (released.len == 0 && pr_now_unix() - merged < PR_RELEASE_WAIT) {
        pr_buf_set(&st->release, STR(SPROTO_CHECK_WAITING));
    } else if (released.len == 0) {
        forgejo_list_drop(&forgejo_status_decl, &released);
        return;
    } else if (pending > 0) {
        pr_buf_set(&st->release, STR(SPROTO_CHECK_RUNNING));
    } else if (failing > 0) {
        pr_buf_set(&st->release, STR(SPROTO_CHECK_FAILED));
    } else {
        pr_buf_set(&st->release, STR(SPROTO_CHECK_PASSED));
    }
    (void)pr_run_span(c, repo, &released, &st->release_started, &st->released, &err);
    pr_buf_set(&st->release_run, STR(""));
    pr_release_run(repo, &released, &st->release_run);
    if (str_eq(buf_str(&st->release), STR(SPROTO_CHECK_RUNNING)) && st->release_started == 0) {
        pr_buf_set(&st->release, STR(SPROTO_CHECK_WAITING));
    }
    forgejo_list_drop(&forgejo_status_decl, &released);
}

void pr_release_run(str repo, const struct forgejo_status_list *statuses, struct buf *out) {
    int64_t run = 0;
    int rank = 3;
    for (size_t i = 0; i < statuses->len; i++) {
        const struct forgejo_status *s = &statuses->items[i];
        int64_t n = pr_run_number(s);
        if (n == 0) {
            continue;
        }
        int64_t pending = 0;
        int64_t failing = 0;
        int64_t neutral = 0;
        pr_tally_one(s, &pending, &failing, &neutral);
        int r = failing > 0 ? 0 : pending > 0 ? 1 : 2;
        if (r < rank) {
            run = n;
            rank = r;
        }
    }
    if (run != 0) {
        buf_format(out, "https://" FORGEJO_HOST "/%.*s/actions/runs/%lld", (int)repo.len, repo.ptr, (long long)run);
    }
}

enum status pr_recent_timings(str repo, struct sproto_timings *out, struct pr_error *err) {
    struct forgejo_client *c = nullptr;
    if (pr_client(&c, err) != status_ok) {
        return status_failed;
    }
    struct forgejo_pr_list closed = {0};
    struct forgejo_error ferr;
    enum status st = forgejo_closed_prs(c, repo, PR_BACKFILL_PRS, &closed, &ferr);
    if (st != status_ok) {
        pr_fail_forgejo(err, &ferr);
    }
    for (size_t i = 0; i < closed.len && st == status_ok; i++) {
        const struct forgejo_pr *p = &closed.items[i];
        if (!p->merged || p->head.sha.len == 0) {
            continue;
        }
        struct forgejo_status_list all = {0};
        if (forgejo_statuses(c, repo, buf_str(&p->head.sha), &all, &ferr) != status_ok) {
            pr_fail_forgejo(err, &ferr);
            st = status_failed;
            break;
        }
        struct forgejo_status_list statuses = {0};
        struct forgejo_status queue = {0};
        bool has_queue = false;
        pr_split_queue(&all, &statuses, &queue, &has_queue);
        decl_drop(&forgejo_status_decl, &queue);
        struct sproto_note n = {0};
        pr_read_stages(c, repo, p, &statuses, &n);
        // The Rust's note took the release's state and times, not its merge commit or run.
        pr_buf_set(&n.merge, STR(""));
        pr_buf_set(&n.release_run, STR(""));
        pr_buf_set(&n.repo, repo);
        n.number = p->number;
        pr_buf_set(&n.state, STR("merged"));
        pr_buf_set(&n.head, buf_str(&p->head.sha));
        pr_forgejo_checks(&statuses, &n);
        n.opened = pr_unix(buf_str(&p->created));
        n.merged = pr_unix(buf_str(&p->merged_at));
        n.updated = n.merged;
        sproto_finished(&n, alloc_heap(), out);
        decl_drop(&sproto_note_decl, &n);
        forgejo_list_drop(&forgejo_status_decl, &statuses);
    }
    forgejo_list_drop(&forgejo_pr_decl, &closed);
    forgejo_client_free(c);
    return st;
}
