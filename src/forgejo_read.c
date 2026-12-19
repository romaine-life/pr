// A pull request on the home Forgejo (forgejo_read.go): the fixed read status writes, the checks
// watch waits on, landing a verified head, ready's steps, and the fresh loop's look at an open PR.
#include "internal.h"

#include <retry.h>
#include <stdatomic.h>
#include <stdlib.h>

// A title that marks a draft, besides Forgejo's own draft flag.
static const str pr_wip_prefixes[] = {STR("WIP:"), STR("[WIP]")};

// Whether s starts with prefix, ASCII letters in either case.
static bool pr_starts_upper(str s, str prefix) {
    if (s.len < prefix.len) {
        return false;
    }
    for (size_t i = 0; i < prefix.len; i++) {
        char c = s.ptr[i];
        if (c >= 'a' && c <= 'z') {
            c = (char)(c - 'a' + 'A');
        }
        if (c != prefix.ptr[i]) {
            return false;
        }
    }
    return true;
}

// s in capitals (ASCII), appended.
static void pr_upper(str s, struct buf *out) {
    for (size_t i = 0; i < s.len; i++) {
        char c = s.ptr[i];
        buf_put_byte(out, c >= 'a' && c <= 'z' ? (char)(c - 'a' + 'A') : c);
    }
}

bool pr_is_draft(const struct forgejo_pr *p) {
    if (p->draft) {
        return true;
    }
    for (size_t i = 0; i < sizeof pr_wip_prefixes / sizeof pr_wip_prefixes[0]; i++) {
        if (pr_starts_upper(buf_str(&p->title), pr_wip_prefixes[i])) {
            return true;
        }
    }
    return false;
}

str pr_pr_state(const struct forgejo_pr *p) {
    if (p->merged) {
        return STR("MERGED");
    }
    if (str_eq(buf_str(&p->state), STR("closed"))) {
        return STR("CLOSED");
    }
    return STR("OPEN");
}

bool pr_conflicted(const struct forgejo_pr *p) {
    return !p->mergeable && !pr_is_draft(p);
}

void pr_tally_one(const struct forgejo_status *s, int64_t *pending, int64_t *failing, int64_t *neutral) {
    str st = buf_str(&s->status);
    if (str_eq(st, STR("pending"))) {
        (*pending)++;
    } else if (str_eq(st, STR("success")) || str_eq(st, STR("skipped"))) {
    } else if (str_eq(st, STR("warning"))) {
        (*neutral)++;
    } else {
        (*failing)++;
    }
}

void pr_tally(const struct forgejo_status_list *statuses, int64_t *pending, int64_t *failing, int64_t *neutral) {
    *pending = 0;
    *failing = 0;
    *neutral = 0;
    for (size_t i = 0; i < statuses->len; i++) {
        pr_tally_one(&statuses->items[i], pending, failing, neutral);
    }
}

int64_t pr_status_run(str url) {
    // Go's /actions/runs/([0-9]+)(/|$), its first match.
    str rest = url;
    for (;;) {
        size_t at = str_find(rest, STR("/actions/runs/"));
        if (at == rest.len) {
            return -1;
        }
        rest = str_slice(rest, at + 14, rest.len);
        size_t d = 0;
        while (d < rest.len && rest.ptr[d] >= '0' && rest.ptr[d] <= '9') {
            d++;
        }
        if (d > 0 && (d == rest.len || rest.ptr[d] == '/')) {
            return pr_atoi(str_slice(rest, 0, d));
        }
    }
}

int64_t pr_run_number(const struct forgejo_status *s) {
    if (forgejo_is_queue_context(buf_str(&s->context), STR(PR_BATCH_CONTEXT))) {
        return 0;
    }
    int64_t n = pr_status_run(buf_str(&s->target_url));
    return n < 0 ? 0 : n;
}

// The run of a pending status, 0 for another.
static int64_t pr_pending_run(const struct forgejo_status *s) {
    if (!str_eq(buf_str(&s->status), STR("pending"))) {
        return 0;
    }
    return pr_run_number(s);
}

// A run a pending status is of, and whether every pending status of it is blocked.
struct pr_blocked_run {
    int64_t run;
    bool blocked;
};

// The statuses' pending runs and whether each is wholly blocked; *count of them, the caller's to
// drop (statuses->len long).
static struct pr_blocked_run *pr_blocked_runs(const struct forgejo_status_list *statuses, size_t *count) {
    struct pr_blocked_run *runs = ALLOC(alloc_heap(), struct pr_blocked_run, statuses->len + 1);
    *count = 0;
    for (size_t i = 0; i < statuses->len; i++) {
        int64_t run = pr_pending_run(&statuses->items[i]);
        if (run == 0) {
            continue;
        }
        bool blocked = str_eq(buf_str(&statuses->items[i].description), STR(PR_BLOCKED_JOB));
        size_t k = 0;
        while (k < *count && runs[k].run != run) {
            k++;
        }
        if (k < *count) {
            runs[k].blocked = runs[k].blocked && blocked;
        } else {
            runs[(*count)++] = (struct pr_blocked_run){run, blocked};
        }
    }
    return runs;
}

enum status pr_mark_abandoned(struct forgejo_status_list *statuses, pr_run_state_fn *run_state, void *context,
                              struct pr_error *err) {
    size_t count = 0;
    struct pr_blocked_run *dead = pr_blocked_runs(statuses, &count);
    enum status st = status_ok;
    struct buf state;
    buf_init(&state, alloc_heap());
    for (size_t k = 0; k < count && st == status_ok; k++) {
        if (!dead[k].blocked) {
            continue;
        }
        bool failed = false;
        for (size_t i = 0; i < statuses->len && !failed; i++) {
            int64_t p = 0;
            int64_t f = 0;
            int64_t n = 0;
            pr_tally_one(&statuses->items[i], &p, &f, &n);
            failed = f > 0 && pr_run_number(&statuses->items[i]) == dead[k].run;
        }
        if (failed) {
            continue;
        }
        buf_clear(&state);
        st = run_state(context, dead[k].run, &state, err);
        dead[k].blocked = str_eq(buf_str(&state), STR("failure")) || str_eq(buf_str(&state), STR("cancelled"));
    }
    buf_drop(&state);
    for (size_t i = 0; i < statuses->len && st == status_ok; i++) {
        int64_t run = pr_pending_run(&statuses->items[i]);
        for (size_t k = 0; k < count; k++) {
            if (dead[k].run == run && dead[k].blocked) {
                pr_buf_set(&statuses->items[i].status, STR(PR_ABANDONED));
            }
        }
    }
    ALLOC_DROP(alloc_heap(), dead, statuses->len + 1);
    return st;
}

void pr_split_queue(struct forgejo_status_list *all, struct forgejo_status_list *ci, struct forgejo_status *queue,
                    bool *has_queue) {
    *has_queue = false;
    for (size_t i = 0; i < all->len; i++) {
        struct forgejo_status *s = &all->items[i];
        if (forgejo_is_queue_context(buf_str(&s->context), STR(FORGEJO_QUEUE_CONTEXT))) {
            if (!*has_queue || forgejo_unix(buf_str(&s->created)) >= forgejo_unix(buf_str(&queue->created))) {
                if (*has_queue) {
                    decl_drop(&forgejo_status_decl, queue);
                }
                *queue = *s;
                *has_queue = true;
            } else {
                decl_drop(&forgejo_status_decl, s);
            }
        } else {
            *DECL_PUSH(*ci, alloc_heap()) = *s;
        }
        *s = (struct forgejo_status){0};
    }
    all->len = 0;
    forgejo_list_drop(&forgejo_status_decl, all);
}

// The run's state, for pr_mark_abandoned: the run's own, from strip-owner's events or Forgejo.
struct pr_run_lookup {
    struct forgejo_client *c;
    str repo;
};

STATUS static enum status pr_looked_up_state(void *context, int64_t run, struct buf *state, struct pr_error *err) {
    struct pr_run_lookup *l = context;
    struct forgejo_run r = {0};
    enum status s = pr_lookup_run(l->c, l->repo, run, &r, err);
    if (s == status_ok) {
        buf_put(state, buf_str(&r.status));
    }
    decl_drop(&forgejo_run_decl, &r);
    return s;
}

// Keeps pull request pr's own runs' statuses in place (MQ-69). A status naming no run, or a run
// Forgejo doesn't know, stays.
STATUS static enum status pr_keep_own(struct forgejo_client *c, str repo, int64_t pr,
                                      struct forgejo_status_list *statuses, struct pr_error *err) {
    size_t kept = 0;
    enum status st = status_ok;
    for (size_t i = 0; i < statuses->len; i++) {
        int64_t run = st == status_ok ? pr_run_number(&statuses->items[i]) : 0;
        int64_t of = 0;
        if (run != 0) {
            st = pr_run_pr(c, repo, run, &of, err);
        }
        if (st == status_ok && run != 0 && of != 0 && of != pr) {
            decl_drop(&forgejo_status_decl, &statuses->items[i]);
        } else {
            statuses->items[kept++] = statuses->items[i];
        }
    }
    statuses->len = kept;
    return st;
}

enum status pr_head_statuses(struct forgejo_client *c, str repo, str sha, int64_t pr, struct forgejo_status_list *ci,
                             struct forgejo_status *queue, bool *has_queue, struct pr_error *err) {
    struct forgejo_status_list all = {0};
    struct forgejo_error ferr;
    *has_queue = false;
    if (forgejo_statuses(c, repo, sha, &all, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        return status_failed;
    }
    pr_split_queue(&all, ci, queue, has_queue);
    if (pr != 0 && pr_keep_own(c, repo, pr, ci, err) != status_ok) {
        forgejo_list_drop(&forgejo_status_decl, ci);
        decl_drop(&forgejo_status_decl, queue);
        *has_queue = false;
        return status_failed;
    }
    struct pr_run_lookup l = {c, repo};
    if (pr_mark_abandoned(ci, pr_looked_up_state, &l, err) != status_ok) {
        forgejo_list_drop(&forgejo_status_decl, ci);
        decl_drop(&forgejo_status_decl, queue);
        *has_queue = false;
        return status_failed;
    }
    return status_ok;
}

static int pr_by_context(const void *a, const void *b) {
    const struct forgejo_status *x = a;
    const struct forgejo_status *y = b;
    return str_compare(buf_str(&x->context), buf_str(&y->context));
}

// A list of lines, kept to show the last few.
static void pr_push_line(struct forgejo_strings *lines, struct buf *line) {
    *DECL_PUSH(*lines, alloc_heap()) = *line;
    buf_init(line, alloc_heap());
}

// The last n of lines, a line each.
static void pr_say_last(struct pr_out w, const struct forgejo_strings *lines, size_t n) {
    size_t from = lines->len > n ? lines->len - n : 0;
    for (size_t i = from; i < lines->len; i++) {
        pr_say(w, "%.*s\n", (int)lines->items[i].len, lines->items[i].ptr);
    }
}

#define PR_SAY_S(b) (int)(b).len, (b).ptr

enum status pr_forgejo_read(const struct pr_ref *r, str local_dir, struct pr_out w, struct pr_ci_result *result,
                            struct pr_error *err) {
    *result = (struct pr_ci_result){0};
    struct forgejo_client *c = nullptr;
    if (pr_client(&c, err) != status_ok) {
        return status_failed;
    }
    enum status st = pr_forgejo_read_on(c, r, local_dir, w, result, err);
    forgejo_client_free(c);
    return st;
}

enum status pr_forgejo_read_on(struct forgejo_client *c, const struct pr_ref *r, str local_dir, struct pr_out w,
                               struct pr_ci_result *result, struct pr_error *err) {
    *result = (struct pr_ci_result){0};
    str repo = buf_str(&r->repo);
    struct forgejo_pr pr = {0};
    struct forgejo_review_list reviews = {0};
    struct forgejo_status_list statuses = {0};
    struct forgejo_status queue = {0};
    bool has_queue = false;
    struct forgejo_strings verdicts = {0};
    struct forgejo_strings review_comments = {0};
    struct forgejo_strings conversation = {0};
    struct buf name;
    struct buf behind;
    struct buf line;
    struct buf state;
    struct buf detail;
    buf_init(&name, alloc_heap());
    buf_init(&behind, alloc_heap());
    buf_init(&line, alloc_heap());
    buf_init(&state, alloc_heap());
    buf_init(&detail, alloc_heap());
    pr_ref_text(r, &name);
    struct forgejo_error ferr;
    enum status st = status_ok;

    if (forgejo_pr(c, repo, r->number, &pr, &ferr) != status_ok ||
        forgejo_reviews(c, repo, r->number, &reviews, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        st = status_failed;
        goto out;
    }
    int64_t behind_n = 0;
    if (forgejo_behind(c, repo, buf_str(&pr.base.ref), buf_str(&pr.head.sha), &behind_n, &ferr) == status_ok) {
        buf_format(&behind, "%lld", (long long)behind_n);
    } else {
        buf_put(&behind, STR("?"));
        behind_n = 0;
    }
    str decision = STR("NONE");
    for (size_t i = 0; i < reviews.len; i++) {
        str rs = buf_str(&reviews.items[i].state);
        if (str_eq(rs, STR("APPROVED"))) {
            decision = STR("APPROVED");
        } else if (str_eq(rs, STR("REQUEST_CHANGES"))) {
            decision = STR("CHANGES_REQUESTED");
        }
        if (!str_eq(rs, STR("PENDING"))) {
            buf_format(&line, "%.*s=%.*s", PR_SAY_S(reviews.items[i].user.login), PR_SAY_S(rs));
            pr_push_line(&verdicts, &line);
        }
    }
    pr_say(w, "PR %.*s \u2014 %.*s\n", PR_SAY_S(name), PR_SAY_S(pr.title));
    pr_say(w, "  %.*s\n", PR_SAY_S(pr.html_url));
    str sha = buf_str(&pr.head.sha);
    str base = buf_str(&pr.base.ref);
    pr_say(w, "  state=%.*s draft=%s review=%.*s head=%.*s (%.*s -> %.*s) behind=%.*s mergeable=%s\n",
           PR_SAY_S(pr_pr_state(&pr)), pr_is_draft(&pr) ? "true" : "false", PR_SAY_S(decision),
           PR_SAY_S(pr_short(sha)), PR_SAY_S(pr.head.ref), PR_SAY_S(base), PR_SAY_S(behind),
           pr_is_draft(&pr) ? "unknown (Forgejo says false for any draft)" : pr.mergeable ? "true" : "false");
    if (verdicts.len > 0) {
        pr_say(w, "  reviews: ");
        for (size_t i = 0; i < verdicts.len; i++) {
            pr_say(w, "%s%.*s", i > 0 ? ", " : "", PR_SAY_S(verdicts.items[i]));
        }
        pr_say(w, "\n");
    }
    if (pr.requested_reviewers.len > 0) {
        pr_say(w, "  review requested from: ");
        for (size_t i = 0; i < pr.requested_reviewers.len; i++) {
            pr_say(w, "%s%.*s", i > 0 ? ", " : "", PR_SAY_S(pr.requested_reviewers.items[i].login));
        }
        pr_say(w, "\n");
    }

    if (pr_head_statuses(c, repo, sha, r->number, &statuses, &queue, &has_queue, err) != status_ok) {
        st = status_failed;
        goto out;
    }
    if (statuses.len > 1) {
        qsort(statuses.items, statuses.len, sizeof statuses.items[0], pr_by_context);
    }
    int64_t pending = 0;
    int64_t failing = 0;
    int64_t neutral = 0;
    pr_tally(&statuses, &pending, &failing, &neutral);
    int64_t scanners = 0;
    int64_t scan_bad = 0;
    pr_say(w, "\nCHECKS (%zu) on %.*s:\n", statuses.len, PR_SAY_S(pr_short(sha)));
    for (size_t i = 0; i < statuses.len; i++) {
        const struct forgejo_status *s = &statuses.items[i];
        buf_clear(&line);
        if (str_eq(buf_str(&s->status), STR("warning"))) {
            buf_put(&line, STR("WARNING (non-blocking; read the check)"));
        } else if (str_eq(buf_str(&s->status), STR(PR_ABANDONED))) {
            buf_put(&line, STR("NEVER RAN"));
        } else {
            pr_upper(buf_str(&s->status), &line);
        }
        if (pr_match(pr_pattern_scanner, buf_str(&s->context), 0, nullptr, nullptr, nullptr)) {
            scanners++;
            if (!str_eq(buf_str(&s->status), STR("success"))) {
                scan_bad++;
            }
        }
        pr_say(w, "  %-12.*s %.*s\n", PR_SAY_S(line), PR_SAY_S(s->context));
    }
    buf_clear(&line);
    if (statuses.len == 0) {
        pr_say(w, "  none: no CI has reported on the head\n");
    }
    pr_write_failures(c, repo, &statuses, w);
    if (has_queue) {
        pr_say(w, "  anvil: %.*s, %.*s\n", PR_SAY_S(queue.status), PR_SAY_S(queue.description));
    }
    if (str_eq(buf_str(&pr.state), STR("open"))) {
        pr_set_lines(c, repo, &pr, w);
    }

    for (size_t i = 0; i < reviews.len; i++) {
        struct forgejo_comment_list cms = {0};
        if (forgejo_review_comments(c, repo, r->number, reviews.items[i].id, &cms, &ferr) != status_ok) {
            pr_fail_forgejo(err, &ferr);
            forgejo_list_drop(&forgejo_comment_decl, &cms);
            st = status_failed;
            goto out;
        }
        for (size_t k = 0; k < cms.len; k++) {
            const struct forgejo_comment *cm = &cms.items[k];
            buf_format(&line, "  %.*s  %.*s:%lld  ", PR_SAY_S(cm->user.login), PR_SAY_S(cm->path), (long long)cm->line);
            pr_first_line(buf_str(&cm->body), &line);
            pr_push_line(&review_comments, &line);
        }
        forgejo_list_drop(&forgejo_comment_decl, &cms);
    }
    struct forgejo_comment_list cms = {0};
    if (forgejo_comments(c, repo, r->number, &cms, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        forgejo_list_drop(&forgejo_comment_decl, &cms);
        st = status_failed;
        goto out;
    }
    for (size_t k = 0; k < cms.len; k++) {
        buf_format(&line, "  %.*s  ", PR_SAY_S(cms.items[k].user.login));
        pr_first_line(buf_str(&cms.items[k].body), &line);
        pr_push_line(&conversation, &line);
    }
    forgejo_list_drop(&forgejo_comment_decl, &cms);
    pr_say(w, "\nREVIEW COMMENTS (%zu):\n", review_comments.len);
    pr_say_last(w, &review_comments, 10);
    pr_say(w, "CONVERSATION (%zu):\n", conversation.len);
    pr_say_last(w, &conversation, 5);

    if (pr.merged) {
        buf_put(&state, STR("merged"));
        buf_put(&detail, STR("merged "));
        pr_clock(buf_str(&pr.merged_at), &detail);
    } else if (str_eq(buf_str(&pr.state), STR("closed"))) {
        buf_put(&state, STR("closed"));
        buf_put(&detail, STR("closed without merge"));
    } else if (pending > 0) {
        buf_put(&state, STR("CI running"));
        buf_format(&detail, "%lld check(s) pending", (long long)pending);
    } else if (failing > 0) {
        buf_put(&state, STR("CI failed"));
        buf_format(&detail, "%lld check(s) failed", (long long)failing);
    } else if (pr_conflicted(&pr)) {
        buf_put(&state, STR("conflict"));
        buf_format(&detail, "rebase onto %.*s", PR_SAY_S(base));
    } else if (pr_is_draft(&pr)) {
        buf_put(&state, STR("draft"));
        buf_put(&detail, pr_draft_detail((int64_t)statuses.len));
    } else if (str_eq(decision, STR("CHANGES_REQUESTED"))) {
        buf_put(&state, STR("changes req."));
        buf_put(&detail, STR("changes requested"));
    } else if (str_eq(decision, STR("APPROVED"))) {
        buf_put(&state, STR("APPROVED"));
        buf_put(&detail, STR("approved"));
    } else {
        buf_put(&state, STR("awaiting"));
        buf_put(&detail, STR("no review required"));
    }
    if (behind_n > 0 && str_eq(buf_str(&pr.state), STR("open"))) {
        buf_format(&detail, " \u00b7 %lld behind %.*s", (long long)behind_n, PR_SAY_S(base));
    }
    struct sproto_note read = {0};
    pr_buf_set(&read.head, sha);
    pr_forgejo_checks(&statuses, &read);
    read.opened = pr_unix(buf_str(&pr.created));
    read.merged = pr_unix(buf_str(&pr.merged_at));
    pr_read_stages(c, repo, &pr, &statuses, &read);
    if (has_queue && str_eq(buf_str(&queue.status), STR("pending")) && str_eq(buf_str(&pr.state), STR("open"))) {
        buf_format(&detail, " \u00b7 %.*s", PR_SAY_S(queue.description));
        pr_buf_set(&read.queue, buf_str(&queue.description));
        pr_buf_set(&read.ahead, buf_str(&queue.target_url));
    }
    pr_note_read(c, r, buf_str(&state), buf_str(&detail), buf_str(&pr.title), buf_str(&pr.html_url), &read);
    decl_drop(&sproto_note_decl, &read);
    if (pr.merged) {
        buf_clear(&line);
        pr_clock(buf_str(&pr.merged_at), &line);
        pr_say(w, "\nmerged into %.*s as %.*s, %.*s\n", PR_SAY_S(base), PR_SAY_S(pr_short(buf_str(&pr.merge_commit_sha))),
               PR_SAY_S(line));
    } else {
        pr_ready_block(w, base, buf_str(&behind), buf_str(&pr.head.ref), local_dir, (int64_t)statuses.len, failing,
                       pending, neutral, scanners, scan_bad);
    }
    *result = (struct pr_ci_result){
        .open = str_eq(buf_str(&pr.state), STR("open")), .failing = failing, .pending = pending};

out:
    buf_drop(&detail);
    buf_drop(&state);
    buf_drop(&line);
    buf_drop(&behind);
    buf_drop(&name);
    forgejo_list_drop(&decl_string, &conversation);
    forgejo_list_drop(&decl_string, &review_comments);
    forgejo_list_drop(&decl_string, &verdicts);
    decl_drop(&forgejo_status_decl, &queue);
    forgejo_list_drop(&forgejo_status_decl, &statuses);
    forgejo_list_drop(&forgejo_review_decl, &reviews);
    decl_drop(&forgejo_pr_decl, &pr);
    return st;
}

// --- The checks watch waits on (ForgejoCI) ------------------------------------------------------------

enum status pr_ci_mark(const struct pr_ci *ci, uint64_t *mark, struct pr_error *err) {
    struct buf params;
    buf_init(&params, alloc_heap());
    decl_json_write(&decl_string, &ci->r->repo, decl_json_compact, &params);
    struct sproto_mark m = {0};
    struct error e;
    enum status s = sproto_call(STR("mark"), buf_str(&params), &sproto_mark_decl, &m, alloc_heap(), &e);
    buf_drop(&params);
    if (s != status_ok) {
        pr_fail_text(err, error_text(&e));
    } else if (!m.listening) {
        pr_fail(err, pr_other, "strip-owner isn't listening for Forgejo's events: no ntfy token on this PC");
        s = status_failed;
    }
    *mark = m.seq;
    decl_drop(&sproto_mark_decl, &m);
    return s;
}

// A pause lasts till the repo's next event or one poll's time, whichever is first, checks running
// or not: an event that never reaches strip-owner costs one poll, not the watch's whole timeout
// (MQ-69: with every event unreadable to it, watches begun while checks ran slept on past their
// PRs' landing till something else moved the repo).
enum status pr_ci_pause(const struct pr_ci *ci, uint64_t mark, uint64_t deadline_ms, struct pr_error *err) {
    uint64_t now = platform_timer_ms();
    uint64_t wait = deadline_ms > now ? deadline_ms - now : 0;
    if (wait > pr_poll_every_ms()) {
        wait = pr_poll_every_ms();
    }
    struct sproto_wait_request req = {.seq = mark, .seconds = (int64_t)(wait / 1000) + 1};
    req.repo = pr_buf_of(buf_str(&ci->r->repo));
    struct buf params;
    buf_init(&params, alloc_heap());
    decl_json_write(&sproto_wait_request_decl, &req, decl_json_compact, &params);
    struct error e;
    enum status s =
        sproto_call_for(wait + 60000, STR("wait"), buf_str(&params), nullptr, nullptr, alloc_heap(), &e);
    if (s != status_ok) {
        pr_fail_text(err, error_text(&e));
    }
    buf_drop(&params);
    decl_drop(&sproto_wait_request_decl, &req);
    return s;
}

void pr_head_checks_drop(struct pr_head_checks *p) {
    buf_drop(&p->sha);
    buf_drop(&p->title);
    buf_drop(&p->url);
    buf_drop(&p->counts);
    buf_drop(&p->failed);
    buf_drop(&p->waiting);
}

static void pr_name_into(struct buf *list, str name) {
    if (list->len > 0) {
        buf_put(list, STR(", "));
    }
    buf_put(list, name);
}

enum status pr_ci_poll(struct pr_ci *ci, struct pr_head_checks *out, struct pr_error *err) {
    str repo = buf_str(&ci->r->repo);
    struct forgejo_pr pr = {0};
    struct forgejo_error ferr;
    if (forgejo_pr(ci->c, repo, ci->r->number, &pr, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        decl_drop(&forgejo_pr_decl, &pr);
        return status_failed;
    }
    pr_buf_set(&ci->base, buf_str(&pr.base.ref));
    struct forgejo_status_list statuses = {0};
    struct forgejo_status queue = {0};
    bool has_queue = false;
    if (pr_head_statuses(ci->c, repo, buf_str(&pr.head.sha), ci->r->number, &statuses, &queue, &has_queue, err) !=
        status_ok) {
        decl_drop(&forgejo_pr_decl, &pr);
        return status_failed;
    }
    int64_t pending = 0;
    int64_t failing = 0;
    int64_t neutral = 0;
    pr_tally(&statuses, &pending, &failing, &neutral);
    pr_buf_set(&out->sha, buf_str(&pr.head.sha));
    pr_buf_set(&out->title, buf_str(&pr.title));
    pr_buf_set(&out->url, buf_str(&pr.html_url));
    out->total = (int64_t)statuses.len;
    out->busy = pending > 0;
    out->failing = failing;
    pr_buf_set(&out->failed, STR(""));
    pr_buf_set(&out->waiting, STR(""));
    for (size_t i = 0; i < statuses.len; i++) {
        int64_t p = 0;
        int64_t f = 0;
        int64_t n = 0;
        pr_tally_one(&statuses.items[i], &p, &f, &n);
        if (f > 0) {
            pr_name_into(&out->failed, buf_str(&statuses.items[i].context));
        } else if (p > 0) {
            pr_name_into(&out->waiting, buf_str(&statuses.items[i].context));
        }
    }
    pr_buf_set(&out->counts, STR(""));
    buf_format(&out->counts, "pending=%lld failing=%lld warning=%lld", (long long)pending, (long long)failing,
               (long long)neutral);
    decl_drop(&forgejo_status_decl, &queue);
    forgejo_list_drop(&forgejo_status_decl, &statuses);
    decl_drop(&forgejo_pr_decl, &pr);
    return status_ok;
}

// Whether a repo runs Forgejo Actions at all.
#define PR_HAS_ACTIONS(X) X(bool, has_actions, "has_actions", .flags = DECL_DEFAULT)
DECL_RECORD(pr_has_actions, PR_HAS_ACTIONS);
DECL_DESCRIBE(pr_has_actions, PR_HAS_ACTIONS, .null_empty = true);

enum status pr_ci_expects(const struct pr_ci *ci, str sha, bool *expects, struct pr_error *err) {
    *expects = false;
    str repo = buf_str(&ci->r->repo);
    struct buf path;
    buf_init(&path, alloc_heap());
    buf_format(&path, "/repos/%.*s", PR_SAY_S(repo));
    struct pr_has_actions h = {0};
    struct forgejo_error ferr;
    enum status s = forgejo_get(ci->c, buf_str(&path), &pr_has_actions_decl, &h, &ferr);
    buf_drop(&path);
    if (s != status_ok) {
        pr_fail_forgejo(err, &ferr);
        return status_failed;
    }
    if (!h.has_actions) {
        return status_ok;
    }
    str refs[] = {sha, buf_str(&ci->base)};
    for (size_t i = 0; i < 2 && !*expects; i++) {
        if (forgejo_has_workflows(ci->c, repo, refs[i], expects, &ferr) != status_ok) {
            pr_fail_forgejo(err, &ferr);
            return status_failed;
        }
    }
    return status_ok;
}

str pr_ci_why_none(const struct pr_ci *ci, str sha) {
    bool has = true;
    struct forgejo_error ferr;
    if (forgejo_has_workflows(ci->c, buf_str(&ci->r->repo), sha, &has, &ferr) == status_ok && !has) {
        return STR("the head has no workflow files, and Forgejo reads a pull request's workflows from its head");
    }
    return STR("a path filter may be why");
}

// --- Landing --------------------------------------------------------------------------------------------

static atomic_uint pr_land_tries = 10;
static atomic_ullong pr_land_every_ms = 3000;

void pr_set_land_pace(unsigned tries, uint64_t every_ms) {
    atomic_store(&pr_land_tries, tries);
    atomic_store(&pr_land_every_ms, every_ms);
}

struct pr_landing {
    struct forgejo_client *c;
    const struct pr_ref *r;
    str head;
    bool force;
    uint32_t tries;     // how many merges were asked
    struct pr_error why; // the last one's failure
};

// One merge: tried again only while Forgejo says to try later (it is still checking the branch).
static enum retry_try pr_merge_once(void *context, uint32_t attempt, struct error *err) {
    struct pr_landing *l = context;
    l->tries = attempt;
    struct forgejo_error ferr;
    if (forgejo_merge(l->c, buf_str(&l->r->repo), l->r->number, l->head, l->force, &ferr) == status_ok) {
        return retry_done;
    }
    pr_fail_forgejo(&l->why, &ferr);
    *err = l->why.text;
    return ferr.kind == forgejo_try_later ? retry_again : retry_refused;
}

STATUS static enum status pr_land_with(struct forgejo_client *c, const struct pr_ref *r, str head, bool force,
                                       struct pr_error *err) {
    unsigned tries = atomic_load(&pr_land_tries);
    uint64_t every = atomic_load(&pr_land_every_ms);
    const struct retry_plan plan = {.what = STR("the merge"),
                                    .tries = tries != 0 ? tries : 1,
                                    .first_pause_ms = every != 0 ? every : 1,
                                    .steady = true};
    struct pr_landing l = {.c = c, .r = r, .head = head, .force = force};
    struct error ignored;
    if (retry_run(&plan, nullptr, pr_merge_once, &l, &ignored) == status_ok) {
        return status_ok;
    }
    // pr's own words, as before: Forgejo's failure, and why it's still failing after the tries.
    *err = l.why;
    if (pr_error_is_forgejo(err, forgejo_try_later)) {
        pr_then(err, " after %u tries: the branch conflicts with its base, or Forgejo is still checking it",
                (unsigned)l.tries);
    }
    return status_failed;
}

enum status pr_land(struct forgejo_client *c, const struct pr_ref *r, str head, struct pr_error *err) {
    return pr_land_with(c, r, head, false, err);
}

enum status pr_force_land(struct forgejo_client *c, const struct pr_ref *r, str head, struct pr_error *err) {
    return pr_land_with(c, r, head, true, err);
}

enum status pr_land_or_merged(struct forgejo_client *c, const struct pr_ref *r, str head, bool *elsewhere,
                              struct pr_error *err) {
    *elsewhere = false;
    if (pr_land(c, r, head, err) == status_ok) {
        return status_ok;
    }
    struct forgejo_pr pr = {0};
    struct forgejo_error ferr;
    if (forgejo_pr(c, buf_str(&r->repo), r->number, &pr, &ferr) == status_ok && pr.merged) {
        *elsewhere = true;
    }
    decl_drop(&forgejo_pr_decl, &pr);
    return *elsewhere ? status_ok : status_failed;
}

// --- Ready ----------------------------------------------------------------------------------------------

// Says what it would do instead of doing it, on a dry run.
static bool pr_would(const struct pr_ready_options *opt, struct pr_out w, const char *what) {
    if (opt->dry_run) {
        pr_say(w, "would %s\n", what);
    }
    return opt->dry_run;
}

// Takes a draft's WIP prefix off its title.
STATUS static enum status pr_drop_wip(struct forgejo_client *c, const struct pr_ref *r, const struct forgejo_pr *pr,
                                      const struct pr_ready_options *opt, struct pr_out w, struct pr_error *err) {
    if (!pr_is_draft(pr) || pr_would(opt, w, "drop the WIP prefix")) {
        return status_ok;
    }
    str title = buf_str(&pr->title);
    for (size_t i = 0; i < sizeof pr_wip_prefixes / sizeof pr_wip_prefixes[0]; i++) {
        if (pr_starts_upper(title, pr_wip_prefixes[i])) {
            title = pr_trim(str_slice(title, pr_wip_prefixes[i].len, title.len));
        }
    }
    struct forgejo_error ferr;
    if (forgejo_set_title(c, buf_str(&r->repo), r->number, title, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        return status_failed;
    }
    return status_ok;
}

enum status pr_require_settled(const struct forgejo_status_list *statuses, struct pr_error *err) {
    int64_t pending = 0;
    int64_t failing = 0;
    int64_t neutral = 0;
    pr_tally(statuses, &pending, &failing, &neutral);
    if (statuses->len == 0 || pending > 0 || failing > 0) {
        pr_fail(err, pr_other,
                "current head is not verified: checks=%zu pending=%lld failing=%lld; not marking ready or merging",
                statuses->len, (long long)pending, (long long)failing);
        return status_failed;
    }
    return status_ok;
}

enum status pr_ready_on(struct forgejo_client *c, const struct pr_ref *r, const struct pr_ready_options *opt,
                        struct pr_out w, pr_hand_fn *hand, struct pr_error *err) {
    str repo = buf_str(&r->repo);
    struct forgejo_pr pr = {0};
    struct forgejo_error ferr;
    struct buf def;
    struct buf name;
    buf_init(&def, alloc_heap());
    buf_init(&name, alloc_heap());
    pr_ref_text(r, &name);
    enum status st = status_ok;
    if (forgejo_pr(c, repo, r->number, &pr, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        st = status_failed;
        goto out;
    }
    if (pr_default_branch(c, repo, &def, err) != status_ok) {
        st = status_failed;
        goto out;
    }
    bool to_default = str_eq(buf_str(&pr.base.ref), buf_str(&def));
    str state = pr_pr_state(&pr);
    if (str_eq(state, STR("MERGED")) && to_default) {
        pr_fail(err, pr_other, "%.*s is MERGED: pull-request merge %.*s follows it to its release", PR_SAY_S(name),
                PR_SAY_S(pr.html_url));
        st = status_failed;
        goto out;
    }
    if (!str_eq(state, STR("OPEN"))) {
        pr_fail(err, pr_other, "%.*s is %.*s", PR_SAY_S(name), PR_SAY_S(state));
        st = status_failed;
        goto out;
    }
    if (opt->local_dir.len > 0 && pr_check_local(opt->local_dir, buf_str(&pr.head.ref), err) != status_ok) {
        st = status_failed;
        goto out;
    }
    if (opt->auto_merge && to_default) {
        if (pr_drop_wip(c, r, &pr, opt, w, err) != status_ok) {
            st = status_failed;
            goto out;
        }
        if (!pr_would(opt, w, "hand it to anvil") && hand(r, err) != status_ok) {
            pr_wrap(err, "not handed over, so nothing lands it: ");
            st = status_failed;
            goto out;
        }
        if (!opt->dry_run) {
            pr_say(w, "anvil lands this PR once CI passes, and strip-owner follows it to its release: nothing to "
                      "wait for\n");
            pr_say_handed_off(w);
        }
        goto out;
    }
    int64_t behind = 0;
    if (forgejo_behind(c, repo, buf_str(&pr.base.ref), buf_str(&pr.head.sha), &behind, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        st = status_failed;
        goto out;
    }
    if (behind > 0) {
        struct buf what;
        buf_init(&what, alloc_heap());
        buf_format(&what, "update the branch from %.*s", PR_SAY_S(pr.base.ref));
        buf_put_byte(&what, '\0');
        bool dry = pr_would(opt, w, what.ptr);
        buf_drop(&what);
        if (!dry) {
            if (pr_update_branch(c, repo, r->number, buf_str(&pr.base.ref), err) != status_ok) {
                st = status_failed;
                goto out;
            }
            pr_wait_for_head_to_move(r, buf_str(&pr.head.sha));
        }
    }
    if (!opt->dry_run) {
        struct buf sink;
        buf_init(&sink, alloc_heap());
        enum status watched = pr_watch(r, STR(""), 30ULL * 60 * 1000, pr_out_buf(&sink), err);
        buf_drop(&sink);
        if (watched != status_ok && err->kind != pr_not_green) {
            st = status_failed;
            goto out;
        }
    }
    decl_drop(&forgejo_pr_decl, &pr);
    pr = (struct forgejo_pr){0};
    if (forgejo_pr(c, repo, r->number, &pr, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        st = status_failed;
        goto out;
    }
    struct forgejo_status_list statuses = {0};
    struct forgejo_status queue = {0};
    bool has_queue = false;
    if (pr_head_statuses(c, repo, buf_str(&pr.head.sha), r->number, &statuses, &queue, &has_queue, err) !=
        status_ok) {
        st = status_failed;
        goto out;
    }
    st = pr_require_settled(&statuses, err);
    decl_drop(&forgejo_status_decl, &queue);
    forgejo_list_drop(&forgejo_status_decl, &statuses);
    if (st != status_ok || pr_drop_wip(c, r, &pr, opt, w, err) != status_ok) {
        st = status_failed;
        goto out;
    }
    struct pr_error landed;
    bool land_failed = false;
    bool elsewhere = false;
    if (opt->auto_merge && !pr_would(opt, w, "squash-merge the verified head and delete the branch")) {
        land_failed = pr_land_or_merged(c, r, buf_str(&pr.head.sha), &elsewhere, &landed) != status_ok;
    }
    if (pr_status_on(c, r, opt->local_dir, w, err) != status_ok) {
        if (land_failed) {
            str l = pr_error_text(&landed);
            pr_wrap(err, "%.*s\n", PR_SAY_S(l));
            err->kind = pr_other;
        }
        st = status_failed;
        goto out;
    }
    if (land_failed) {
        *err = landed;
        pr_wrap(err, "merge: ");
        st = status_failed;
        goto out;
    }
    if (opt->dry_run) {
    } else if (elsewhere) {
        pr_say(w, "\nalready merged into %.*s while this waited: nothing left to run\n", PR_SAY_S(pr.base.ref));
    } else if (opt->auto_merge) {
        pr_say(w, "\nlanded on %.*s, branch deleted: nothing left to run\n", PR_SAY_S(pr.base.ref));
    } else {
        pr_say(w, "\nleft open: --no-auto-merge\n");
    }

out:
    buf_drop(&name);
    buf_drop(&def);
    decl_drop(&forgejo_pr_decl, &pr);
    return st;
}

enum status pr_update_branch(struct forgejo_client *c, str repo, int64_t n, str base, struct pr_error *err) {
    struct forgejo_error ferr;
    enum status s;
    if (str_starts_with(base, STR("ours/"))) {
        struct buf path;
        buf_init(&path, alloc_heap());
        buf_format(&path, "/repos/%.*s/pulls/%lld/update?style=rebase", PR_SAY_S(repo), (long long)n);
        s = forgejo_request(c, STR("POST"), buf_str(&path), nullptr, &ferr);
        buf_drop(&path);
    } else {
        s = forgejo_update_branch(c, repo, n, &ferr);
    }
    if (s != status_ok) {
        pr_fail_forgejo(err, &ferr);
    }
    return s;
}

// --- The fresh loop's look at one PR --------------------------------------------------------------------

bool pr_forgejo_fresh(const struct pr_ref *r, struct pr_out w) {
    struct buf stamp;
    struct buf name;
    buf_init(&stamp, alloc_heap());
    buf_init(&name, alloc_heap());
    pr_now_clock(&stamp);
    pr_ref_text(r, &name);
    str repo = buf_str(&r->repo);
    bool keep = true;
    struct forgejo_client *c = nullptr;
    struct forgejo_pr pr = {0};
    struct forgejo_error ferr;
    struct pr_error err;
    struct buf detail;
    buf_init(&detail, alloc_heap());
    if (pr_client(&c, &err) != status_ok) {
        str e = pr_error_text(&err);
        pr_say(w, "%.*s %.*s: %.*s, keeping\n", PR_SAY_S(stamp), PR_SAY_S(name), PR_SAY_S(e));
        goto out;
    }
    if (forgejo_pr(c, repo, r->number, &pr, &ferr) != status_ok) {
        pr_say(w, "%.*s %.*s: could not read, keeping\n", PR_SAY_S(stamp), PR_SAY_S(name));
        goto out;
    }
    str state = pr_pr_state(&pr);
    if (str_eq(state, STR("MERGED"))) {
        buf_format(&detail, "merged as %.*s", PR_SAY_S(pr_short(buf_str(&pr.merge_commit_sha))));
        pr_note(c, r, STR("merged"), buf_str(&detail), buf_str(&pr.title), buf_str(&pr.html_url));
        pr_say(w, "%.*s %.*s merged\n", PR_SAY_S(stamp), PR_SAY_S(name));
        keep = false;
        goto out;
    }
    if (str_eq(state, STR("CLOSED"))) {
        pr_note(c, r, STR("closed"), STR("closed without merge"), buf_str(&pr.title), buf_str(&pr.html_url));
        pr_say(w, "%.*s %.*s closed\n", PR_SAY_S(stamp), PR_SAY_S(name));
        keep = false;
        goto out;
    }
    if (pr_is_draft(&pr)) {
        goto out;
    }
    str base = buf_str(&pr.base.ref);
    if (pr_conflicted(&pr)) {
        pr_say(w, "%.*s %.*s conflicts with %.*s: needs a rebase\n", PR_SAY_S(stamp), PR_SAY_S(name), PR_SAY_S(base));
        buf_format(&detail, "rebase onto %.*s", PR_SAY_S(base));
        pr_note(c, r, STR("conflict"), buf_str(&detail), buf_str(&pr.title), buf_str(&pr.html_url));
        goto out;
    }
    int64_t behind = 0;
    if (forgejo_behind(c, repo, base, buf_str(&pr.head.sha), &behind, &ferr) == status_ok && behind > 0) {
        struct buf def;
        buf_init(&def, alloc_heap());
        bool stacked = pr_default_branch(c, repo, &def, &err) != status_ok || !str_eq(base, buf_str(&def));
        buf_drop(&def);
        if (stacked) {
            pr_say(w, "%.*s %.*s behind %.*s, stacked: left alone\n", PR_SAY_S(stamp), PR_SAY_S(name), PR_SAY_S(base));
            goto out;
        }
        pr_say(w, "%.*s %.*s behind %.*s: updating\n", PR_SAY_S(stamp), PR_SAY_S(name), PR_SAY_S(base));
        if (pr_update_branch(c, repo, r->number, base, &err) != status_ok) {
            str e = pr_error_text(&err);
            pr_say(pr_out_stderr(), "%.*s %.*s: %.*s\n", PR_SAY_S(stamp), PR_SAY_S(name), PR_SAY_S(e));
            goto out;
        }
        pr_say(w, "%.*s %.*s updated\n", PR_SAY_S(stamp), PR_SAY_S(name));
    }

out:
    buf_drop(&detail);
    decl_drop(&forgejo_pr_decl, &pr);
    forgejo_client_free(c);
    buf_drop(&name);
    buf_drop(&stamp);
    return keep;
}

// --- The set a PR lands in (MQ-27) ------------------------------------------------------------------------

STATUS static enum status pr_write_set(struct forgejo_client *c, str repo, const struct forgejo_pr *pr,
                                       struct pr_out w, struct pr_error *err) {
    struct forgejo_error ferr;
    bool on = false;
    if (forgejo_sets_on(c, repo, &on, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        return status_failed;
    }
    struct buf line;
    buf_init(&line, alloc_heap());
    if (!on) {
        struct forgejo_strings links = {0};
        enum status s = status_ok;
        for (int kind = 0; kind < 2 && s == status_ok; kind++) {
            struct forgejo_dependency_list rel = {0};
            s = kind == 0 ? forgejo_dependencies(c, repo, pr->number, &rel, &ferr)
                          : forgejo_blocks(c, repo, pr->number, &rel, &ferr);
            if (s != status_ok) {
                pr_fail_forgejo(err, &ferr);
            }
            for (size_t i = 0; i < rel.len && s == status_ok; i++) {
                const struct forgejo_dependency *d = &rel.items[i];
                if (d->pull_request.some && str_eq(buf_str(&d->state), STR("open"))) {
                    buf_format(&line, "  %s ", kind == 0 ? "depends on" : "depended on by");
                    forgejo_dependency_id(d, &line);
                    buf_format(&line, "  %.*s", PR_SAY_S(d->title));
                    pr_push_line(&links, &line);
                }
            }
            forgejo_list_drop(&forgejo_dependency_decl, &rel);
        }
        if (s == status_ok && links.len > 0) {
            pr_say(w,
                   "\nLINKS (%zu), no set: %.*s lacks " FORGEJO_SET_TOPIC
                   ", so each lands alone, Forgejo holding a PR until what it depends on lands or closes:\n",
                   links.len, PR_SAY_S(repo));
            pr_say_last(w, &links, links.len);
        }
        forgejo_list_drop(&decl_string, &links);
        buf_drop(&line);
        return s;
    }
    struct forgejo_set set = {0};
    struct forgejo_outside_links outside = {0};
    if (forgejo_set(c, repo, pr, &set, &outside, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        buf_drop(&line);
        return status_failed;
    }
    enum status s = status_ok;
    if (set.len > 0) {
        const struct forgejo_set_member *root = forgejo_set_root(&set);
        buf_clear(&line);
        forgejo_set_member_id(root, &line);
        pr_say(w, "\nSET (%zu), lands as one from its root %.*s; its test is " PR_SET_TEST_CONTEXT " on every head:\n",
               set.len, PR_SAY_S(line));
        for (size_t k = 0; k <= set.len && s == status_ok; k++) {
            // The root first, then the rest in the set's order.
            const struct forgejo_set_member *m = k == 0 ? root : &set.items[k - 1];
            if (k > 0 && m == root) {
                continue;
            }
            buf_clear(&line);
            forgejo_set_member_id(m, &line);
            buf_put(&line, STR(" ("));
            if (m->upstream.len == 0) {
                buf_put(&line, STR("root"));
            } else {
                buf_put(&line, STR("on "));
                for (size_t i = 0; i < m->upstream.len; i++) {
                    buf_format(&line, "%s%.*s", i > 0 ? ", " : "", PR_SAY_S(m->upstream.items[i]));
                }
            }
            bool queued = false;
            for (size_t i = 0; i < m->pr.labels.len && !queued; i++) {
                queued = forgejo_is_queue_label(buf_str(&m->pr.labels.items[i].name));
            }
            const char *in_line = pr_is_draft(&m->pr) ? "draft, not in line" : queued ? "in line" : "not handed over";
            struct forgejo_status_list statuses = {0};
            if (forgejo_statuses(c, buf_str(&m->repo), buf_str(&m->pr.head.sha), &statuses, &ferr) != status_ok) {
                pr_fail_forgejo(err, &ferr);
                s = status_failed;
                break;
            }
            const struct forgejo_status *test = nullptr;
            const struct forgejo_status *q = nullptr;
            for (size_t i = 0; i < statuses.len; i++) {
                str ctx = buf_str(&statuses.items[i].context);
                if (test == nullptr && forgejo_is_queue_context(ctx, STR(PR_SET_TEST_CONTEXT))) {
                    test = &statuses.items[i];
                }
                if (q == nullptr && forgejo_is_queue_context(ctx, STR(FORGEJO_QUEUE_CONTEXT))) {
                    q = &statuses.items[i];
                }
            }
            buf_format(&line, ")  %.*s  head=%.*s  %s  set's test: ", PR_SAY_S(pr_pr_state(&m->pr)),
                       PR_SAY_S(pr_short(buf_str(&m->pr.head.sha))), in_line);
            if (test == nullptr) {
                buf_put(&line, STR("not run"));
            } else {
                pr_upper(buf_str(&test->status), &line);
            }
            pr_say(w, "  %.*s  %.*s\n", PR_SAY_S(line), PR_SAY_S(m->pr.title));
            if (q != nullptr) {
                pr_say(w, "      anvil: %.*s, %.*s\n", PR_SAY_S(q->status), PR_SAY_S(q->description));
            }
            forgejo_list_drop(&forgejo_status_decl, &statuses);
        }
    }
    if (s == status_ok) {
        if (set.len == 0 && outside.len > 0) {
            pr_say(w, "\nSET: none\n");
        }
        for (size_t i = 0; i < outside.len; i++) {
            buf_clear(&line);
            forgejo_outside_link_why(&outside.items[i], &line);
            pr_say(w, "  not in the set: %.*s\n", PR_SAY_S(line));
        }
    }
    forgejo_outside_links_drop(&outside);
    forgejo_set_drop(&set);
    buf_drop(&line);
    return s;
}

void pr_set_lines(struct forgejo_client *c, str repo, const struct forgejo_pr *pr, struct pr_out w) {
    struct pr_error err;
    if (pr_write_set(c, repo, pr, w, &err) != status_ok) {
        str e = pr_error_text(&err);
        pr_say(w, "\nSET: not read: %.*s\n", PR_SAY_S(e));
    }
}
