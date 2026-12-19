// A failed check's log, cut to what says why (logs.go's failure lines): the failing step's log, or
// the end of the job's when no step failed, its lines that name an error kept with the ones after
// them and the log's last lines.
#include "internal.h"

#include <retry.h>
#include <stdatomic.h>
#include <stdlib.h>
#include <string.h>

// A step this short is shown whole.
#define PR_SHORT_STEP 40
// The lines kept after one that names an error.
#define PR_AFTER_MATCH 2
// The log's last lines, always kept.
#define PR_FAILURE_TAIL 15
// The most lines a failure shows.
#define PR_FAILURE_LIMIT 60
// What a job's need on a job of a called workflow starts with.
#define PR_NAMESPACED "__namespace."

static void pr_lines_push(struct forgejo_strings *lines, str s) {
    struct buf *b = DECL_PUSH(*lines, alloc_heap());
    *b = pr_buf_of(s);
}

// s without the bytes in cutset at its end.
static str pr_trim_right(str s, str cutset) {
    while (s.len > 0 && memchr(cutset.ptr, s.ptr[s.len - 1], cutset.len) != nullptr) {
        s = str_slice(s, 0, s.len - 1);
    }
    return s;
}

void pr_log_lines(str raw, struct forgejo_strings *out) {
    str text = pr_trim_right(raw, STR("\r\n"));
    if (text.len == 0) {
        return;
    }
    struct buf a;
    struct buf b;
    buf_init(&a, alloc_heap());
    buf_init(&b, alloc_heap());
    size_t from = 0;
    while (from <= text.len) {
        size_t nl = str_find(str_slice(text, from, text.len), STR("\n"));
        str line = str_slice(text, from, nl);
        buf_clear(&a);
        buf_clear(&b);
        pr_strip_pattern(pr_pattern_log_stamp, line, &a);
        pr_strip_pattern(pr_pattern_ansi, buf_str(&a), &b);
        pr_lines_push(out, pr_trim_right(buf_str(&b), STR("\r ")));
        from += nl + 1;
    }
    buf_drop(&b);
    buf_drop(&a);
}

void pr_error_lines(const struct forgejo_strings *lines, struct forgejo_strings *out) {
    if (lines->len <= PR_SHORT_STEP) {
        for (size_t i = 0; i < lines->len; i++) {
            pr_lines_push(out, buf_str(&lines->items[i]));
        }
        return;
    }
    bool *keep = ALLOC_ZEROED(alloc_heap(), bool, lines->len);
    for (size_t i = 0; i < lines->len; i++) {
        if (pr_match(pr_pattern_error_word, buf_str(&lines->items[i]), 0, nullptr, nullptr, nullptr)) {
            for (size_t j = i; j <= i + PR_AFTER_MATCH && j < lines->len; j++) {
                keep[j] = true;
            }
        }
    }
    for (size_t i = lines->len - PR_FAILURE_TAIL; i < lines->len; i++) {
        keep[i] = true;
    }
    size_t picked = 0;
    for (size_t i = 0; i < lines->len; i++) {
        picked += keep[i] ? 1 : 0;
    }
    // Only the last PR_FAILURE_LIMIT of those picked.
    for (size_t i = 0; i < lines->len && picked > PR_FAILURE_LIMIT; i++) {
        if (keep[i]) {
            keep[i] = false;
            picked--;
        }
    }
    size_t next = 0;
    struct buf note;
    buf_init(&note, alloc_heap());
    for (size_t i = 0; i < lines->len; i++) {
        if (!keep[i]) {
            continue;
        }
        if (i > next) {
            buf_clear(&note);
            buf_format(&note, "... %zu lines not shown", i - next);
            pr_lines_push(out, buf_str(&note));
        }
        pr_lines_push(out, buf_str(&lines->items[i]));
        next = i + 1;
    }
    buf_drop(&note);
    ALLOC_DROP(alloc_heap(), keep, lines->len);
}

bool pr_job_url(str url, int64_t *run, int64_t *job) {
    // Go's /actions/runs/([0-9]+)/jobs/([0-9]+), its first match.
    str rest = url;
    for (;;) {
        size_t at = str_find(rest, STR("/actions/runs/"));
        if (at == rest.len) {
            return false;
        }
        rest = str_slice(rest, at + 14, rest.len);
        size_t d = 0;
        while (d < rest.len && rest.ptr[d] >= '0' && rest.ptr[d] <= '9') {
            d++;
        }
        str after;
        if (d > 0 && pr_strip_prefix(str_slice(rest, d, rest.len), STR("/jobs/"), &after)) {
            size_t e = 0;
            while (e < after.len && after.ptr[e] >= '0' && after.ptr[e] <= '9') {
                e++;
            }
            if (e > 0) {
                *run = pr_atoi(str_slice(rest, 0, d));
                *job = pr_atoi(str_slice(after, 0, e));
                return true;
            }
        }
    }
}

const struct forgejo_job *pr_job_at(const struct forgejo_job_list *jobs, int64_t index) {
    for (size_t i = 0; i < jobs->len; i++) {
        int64_t run = 0;
        int64_t job = 0;
        if (pr_job_url(buf_str(&jobs->items[i].html_url), &run, &job) && job == index) {
            return &jobs->items[i];
        }
    }
    return nullptr;
}

void pr_called_jobs(const struct forgejo_job *j, struct forgejo_strings *out) {
    for (size_t i = 0; i < j->needs.len; i++) {
        str rest;
        str hash;
        str name;
        if (pr_strip_prefix(buf_str(&j->needs.items[i]), STR(PR_NAMESPACED), &rest) &&
            pr_cut(rest, STR("."), &hash, &name) && hash.len > 0) {
            pr_lines_push(out, name);
        }
    }
}

void pr_plain_needs(const struct buf *needs, size_t count, struct forgejo_strings *out) {
    for (size_t i = 0; i < count; i++) {
        str n = buf_str(&needs[i]);
        str rest;
        if (pr_strip_prefix(n, STR(PR_NAMESPACED), &rest)) {
            str hash;
            if (!pr_cut(rest, STR("."), &hash, &n)) {
                n = STR("");
            }
        }
        bool seen = false;
        for (size_t k = 0; k < out->len && !seen; k++) {
            seen = str_eq(buf_str(&out->items[k]), n);
        }
        if (!seen) {
            pr_lines_push(out, n);
        }
    }
}

// The list's items joined with ", ", appended.
static void pr_join(const struct forgejo_strings *l, struct buf *out) {
    for (size_t i = 0; i < l->len; i++) {
        if (i > 0) {
            buf_put(out, STR(", "));
        }
        buf_put(out, buf_str(&l->items[i]));
    }
}

void pr_no_log_reason(const struct forgejo_job *j, str err, struct buf *out) {
    struct forgejo_strings names = {0};
    pr_called_jobs(j, &names);
    if (names.len > 0) {
        buf_put(out, STR("no log of its own: it calls a shared workflow, whose jobs "));
        pr_join(&names, out);
        buf_put(out, STR(" ran its steps and hold its log"));
    } else if (j->needs.len > 0 && !str_eq(buf_str(&j->status), STR("success")) &&
               !str_eq(buf_str(&j->status), STR("skipped"))) {
        pr_plain_needs(j->needs.items, j->needs.len, &names);
        buf_put(out, STR("never ran, so it has no log: it needs "));
        pr_join(&names, out);
    } else {
        buf_put(out, err);
    }
    forgejo_list_drop(&decl_string, &names);
}

enum status pr_run_jobs(struct forgejo_client *c, str repo, int64_t index, struct forgejo_job_list *out,
                        struct pr_error *err) {
    struct forgejo_run run = {0};
    struct forgejo_error ferr;
    enum status s = forgejo_run(c, repo, index, &run, &ferr);
    if (s != status_ok) {
        pr_fail_forgejo(err, &ferr);
    } else if (run.id == 0) {
        pr_fail(err, pr_other, "%.*s has no run %lld", (int)repo.len, repo.ptr, (long long)index);
        s = status_failed;
    } else if (forgejo_jobs(c, repo, run.id, out, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        s = status_failed;
    }
    decl_drop(&forgejo_run_decl, &run);
    return s;
}

// The lines that say why the check of s failed, appended to out.
STATUS static enum status pr_failure_lines(struct forgejo_client *c, str repo, const struct forgejo_status *s,
                                           struct forgejo_strings *out, struct pr_error *err) {
    int64_t run = 0;
    int64_t index = 0;
    if (!pr_job_url(buf_str(&s->target_url), &run, &index)) {
        struct buf line;
        buf_init(&line, alloc_heap());
        buf_format(&line, "%.*s %.*s", (int)s->description.len, s->description.ptr, (int)s->target_url.len,
                   s->target_url.ptr);
        pr_lines_push(out, pr_trim(buf_str(&line)));
        buf_drop(&line);
        return status_ok;
    }
    struct forgejo_job_list jobs = {0};
    if (pr_run_jobs(c, repo, run, &jobs, err) != status_ok) {
        return status_failed;
    }
    const struct forgejo_job *listed = pr_job_at(&jobs, index);
    if (listed == nullptr) {
        forgejo_list_drop(&forgejo_job_decl, &jobs);
        pr_fail(err, pr_other, "run %lld has no job %lld", (long long)run, (long long)index);
        return status_failed;
    }
    struct forgejo_job job = {0};
    struct forgejo_error ferr;
    enum status st = forgejo_job(c, repo, listed->id, &job, &ferr);
    forgejo_list_drop(&forgejo_job_decl, &jobs);
    if (st != status_ok) {
        pr_fail_forgejo(err, &ferr);
        decl_drop(&forgejo_job_decl, &job);
        return status_failed;
    }
    const struct forgejo_step *failed = nullptr;
    for (size_t i = 0; i < job.steps.len && failed == nullptr; i++) {
        if (str_eq(buf_str(&job.steps.items[i].status), STR("failure"))) {
            failed = &job.steps.items[i];
        }
    }
    struct buf heading;
    buf_init(&heading, alloc_heap());
    struct buf raw;
    buf_init(&raw, alloc_heap());
    if (failed != nullptr) {
        buf_format(&heading, "step %lld, %.*s:", (long long)failed->number, (int)failed->name.len, failed->name.ptr);
        st = forgejo_step_log(c, repo, job.id, failed->number, &raw, &ferr);
    } else {
        buf_put(&heading, STR("no step failed; the end of its log:"));
        st = forgejo_job_log(c, repo, job.id, 0, &raw, &ferr);
    }
    if (st != status_ok && ferr.kind == forgejo_no_log) {
        struct buf why;
        buf_init(&why, alloc_heap());
        pr_no_log_reason(&job, forgejo_error_text(&ferr), &why);
        pr_lines_push(out, buf_str(&why));
        buf_drop(&why);
        st = status_ok;
    } else if (st != status_ok) {
        pr_fail_forgejo(err, &ferr);
    } else {
        struct forgejo_strings lines = {0};
        pr_log_lines(buf_str(&raw), &lines);
        pr_lines_push(out, buf_str(&heading));
        if (lines.len == 0) {
            pr_lines_push(out, STR("(the step wrote nothing)"));
        } else {
            pr_error_lines(&lines, out);
        }
        forgejo_list_drop(&decl_string, &lines);
    }
    buf_drop(&raw);
    buf_drop(&heading);
    decl_drop(&forgejo_job_decl, &job);
    return st;
}

void pr_write_failures(struct forgejo_client *c, str repo, const struct forgejo_status_list *statuses,
                       struct pr_out w) {
    bool wrote = false;
    for (size_t i = 0; i < statuses->len; i++) {
        const struct forgejo_status *s = &statuses->items[i];
        str st = buf_str(&s->status);
        if (str_eq(st, STR("pending")) || str_eq(st, STR("success")) || str_eq(st, STR("skipped")) ||
            str_eq(st, STR("warning"))) {
            continue;
        }
        if (!wrote) {
            pr_say(w, "\nFAILED CHECKS:\n");
            wrote = true;
        }
        pr_say(w, "  %.*s\n", (int)s->context.len, s->context.ptr);
        struct forgejo_strings lines = {0};
        struct pr_error err;
        if (pr_failure_lines(c, repo, s, &lines, &err) != status_ok) {
            str e = pr_error_text(&err);
            pr_say(w, "    reading its log failed: %.*s\n", (int)e.len, e.ptr);
        } else {
            for (size_t k = 0; k < lines.len; k++) {
                pr_say(w, "    %.*s\n", (int)lines.items[k].len, lines.items[k].ptr);
            }
        }
        forgejo_list_drop(&decl_string, &lines);
    }
}

// --- pull-request logs ----------------------------------------------------------------------------

// How often a follow asks for more. Forgejo tells nothing when a job's log grows, so this is a
// poll, of two API calls per run, only while someone follows.
static _Atomic uint64_t pr_follow_every_ms = 2000;

void pr_set_follow_every_ms(uint64_t ms) {
    pr_follow_every_ms = ms;
}

void pr_jobs_push(struct pr_jobs *l, const struct forgejo_job *j) {
    if (l->len == l->cap) {
        size_t cap = l->cap == 0 ? 8 : l->cap * 2;
        l->items = l->items == nullptr ? ALLOC(alloc_heap(), const struct forgejo_job *, cap)
                                       : ALLOC_RESIZE(alloc_heap(), l->items, l->cap, cap);
        l->cap = cap;
    }
    l->items[l->len++] = j;
}

void pr_jobs_drop(struct pr_jobs *l) {
    if (l->items != nullptr) {
        ALLOC_DROP(alloc_heap(), l->items, l->cap);
    }
    *l = (struct pr_jobs){0};
}

static bool pr_jobs_has(const struct pr_jobs *l, int64_t id) {
    for (size_t i = 0; i < l->len; i++) {
        if (l->items[i]->id == id) {
            return true;
        }
    }
    return false;
}

void pr_with_called(const struct pr_jobs *picked, const struct forgejo_job_list *all, struct pr_jobs *out) {
    for (size_t i = 0; i < picked->len; i++) {
        const struct forgejo_job *p = picked->items[i];
        if (!pr_jobs_has(out, p->id)) {
            pr_jobs_push(out, p);
        }
        struct forgejo_strings names = {0};
        pr_called_jobs(p, &names);
        for (size_t n = 0; n < names.len; n++) {
            for (size_t k = 0; k < all->len; k++) {
                const struct forgejo_job *j = &all->items[k];
                if (str_eq(buf_str(&j->name), buf_str(&names.items[n])) && j->id != p->id &&
                    !pr_jobs_has(out, j->id)) {
                    pr_jobs_push(out, j);
                }
            }
        }
        forgejo_list_drop(&decl_string, &names);
    }
}

void pr_runs_push(struct pr_runs *l, int64_t n) {
    if (l->len == l->cap) {
        size_t cap = l->cap == 0 ? 8 : l->cap * 2;
        l->items = l->items == nullptr ? ALLOC(alloc_heap(), int64_t, cap)
                                       : ALLOC_RESIZE(alloc_heap(), l->items, l->cap, cap);
        l->cap = cap;
    }
    l->items[l->len++] = n;
}

bool pr_runs_has(const struct pr_runs *l, int64_t n) {
    for (size_t i = 0; i < l->len; i++) {
        if (l->items[i] == n) {
            return true;
        }
    }
    return false;
}

void pr_runs_drop(struct pr_runs *l) {
    if (l->items != nullptr) {
        ALLOC_DROP(alloc_heap(), l->items, l->cap);
    }
    *l = (struct pr_runs){0};
}

void pr_log_target_drop(struct pr_log_target *t) {
    pr_ref_drop(&t->pr);
    buf_drop(&t->repo);
}

bool pr_run_url(str s, str *repo, int64_t *run, int64_t *job) {
    // Go's ^https://forgejo.romaine.life/([^/]+/[^/]+)/actions/runs/([0-9]+)(?:/jobs/([0-9]+))?
    str rest;
    if (!pr_strip_prefix(s, STR("https://" FORGEJO_HOST "/"), &rest)) {
        return false;
    }
    str owner;
    str after;
    str name;
    str tail;
    if (!pr_cut(rest, STR("/"), &owner, &after) || owner.len == 0 || !pr_cut(after, STR("/"), &name, &tail) ||
        name.len == 0 || !pr_strip_prefix(tail, STR("actions/runs/"), &tail)) {
        return false;
    }
    size_t d = 0;
    while (d < tail.len && tail.ptr[d] >= '0' && tail.ptr[d] <= '9') {
        d++;
    }
    if (d == 0) {
        return false;
    }
    *repo = str_slice(rest, 0, owner.len + 1 + name.len);
    *run = pr_atoi(str_slice(tail, 0, d));
    *job = -1;
    str jobs;
    if (pr_strip_prefix(str_slice(tail, d, tail.len), STR("/jobs/"), &jobs)) {
        size_t e = 0;
        while (e < jobs.len && jobs.ptr[e] >= '0' && jobs.ptr[e] <= '9') {
            e++;
        }
        if (e > 0) {
            *job = pr_atoi(str_slice(jobs, 0, e));
        }
    }
    return true;
}

enum status pr_parse_log_target(const str *args, size_t count, struct pr_log_target *t, size_t *used,
                                struct pr_error *err) {
    *t = (struct pr_log_target){.job = -1};
    buf_init(&t->repo, alloc_heap());
    str repo;
    if (count > 0 && pr_run_url(args[0], &repo, &t->run, &t->job)) {
        buf_init(&t->pr.repo, alloc_heap());
        buf_put(&t->repo, repo);
        *used = 1;
        return status_ok;
    }
    if (pr_parse_ref(args, count, &t->pr, used, err) != status_ok) {
        return status_failed;
    }
    buf_put(&t->repo, buf_str(&t->pr.repo));
    return status_ok;
}

static int pr_compare_i64(const void *a, const void *b) {
    int64_t x = *(const int64_t *)a;
    int64_t y = *(const int64_t *)b;
    return (x > y) - (x < y);
}

enum status pr_target_runs(struct forgejo_client *c, const struct pr_log_target *t, struct pr_runs *out,
                           struct pr_error *err) {
    if (t->run != 0) {
        pr_runs_push(out, t->run);
        return status_ok;
    }
    str repo = buf_str(&t->repo);
    struct forgejo_pr pr = {0};
    struct forgejo_status_list statuses = {0};
    struct forgejo_error ferr;
    enum status s = forgejo_pr(c, repo, t->pr.number, &pr, &ferr);
    if (s == status_ok) {
        s = forgejo_statuses(c, repo, buf_str(&pr.head.sha), &statuses, &ferr);
    }
    // The runs of this pull request only (MQ-69): the head commit's statuses come from every run on
    // it, so a pull request opened again on a closed one's commit named the closed one's runs too, and
    // its failed job was the log shown (ix/source#23 showed #22's check-build).
    struct pr_runs named = {0};
    if (s != status_ok) {
        pr_fail_forgejo(err, &ferr);
    } else {
        for (size_t i = 0; i < statuses.len; i++) {
            int64_t run = 0;
            int64_t job = 0;
            if (pr_job_url(buf_str(&statuses.items[i].target_url), &run, &job) && !pr_runs_has(&named, run)) {
                pr_runs_push(&named, run);
            }
        }
        for (size_t i = 0; i < named.len && s == status_ok; i++) {
            int64_t of = 0;
            s = pr_run_pr(c, repo, named.items[i], &of, err);
            if (s == status_ok && of == t->pr.number) {
                pr_runs_push(out, named.items[i]);
            }
        }
    }
    if (s == status_ok) {
        if (out->len == 0) {
            struct buf name;
            buf_init(&name, alloc_heap());
            pr_ref_text(&t->pr, &name);
            str sha = pr_short(buf_str(&pr.head.sha));
            pr_fail(err, pr_other, "no run of %.*s has reported on %.*s, its head", (int)name.len, name.ptr,
                    (int)sha.len, sha.ptr);
            buf_drop(&name);
            s = status_failed;
        } else {
            qsort(out->items, out->len, sizeof out->items[0], pr_compare_i64);
        }
    }
    pr_runs_drop(&named);
    forgejo_list_drop(&forgejo_status_decl, &statuses);
    decl_drop(&forgejo_pr_decl, &pr);
    return s;
}

enum status pr_list_jobs(struct forgejo_client *c, str repo, const struct pr_runs *runs, struct forgejo_job_list *out,
                         struct pr_error *err) {
    for (size_t i = 0; i < runs->len; i++) {
        struct forgejo_job_list jobs = {0};
        if (pr_run_jobs(c, repo, runs->items[i], &jobs, err) != status_ok) {
            forgejo_list_drop(&forgejo_job_decl, &jobs);
            return status_failed;
        }
        for (size_t k = 0; k < jobs.len; k++) {
            *DECL_PUSH(*out, alloc_heap()) = jobs.items[k];
        }
        // The items moved into out: only the list's own memory is given back.
        if (jobs.items != nullptr) {
            ALLOC_DROP(jobs.a, jobs.items, jobs.cap);
        }
    }
    return status_ok;
}

enum status pr_named(const struct forgejo_job_list *jobs, const struct pr_log_target *t,
                     const struct pr_log_options *opt, struct pr_jobs *out, struct pr_error *err) {
    if (t->job >= 0) {
        const struct forgejo_job *j = pr_job_at(jobs, t->job);
        if (j == nullptr) {
            pr_fail(err, pr_other, "run %lld has no job %lld", (long long)t->run, (long long)t->job);
            return status_failed;
        }
        pr_jobs_push(out, j);
        return status_ok;
    }
    if (opt->job.len > 0) {
        for (size_t i = 0; i < jobs->len; i++) {
            if (str_eq(buf_str(&jobs->items[i].name), opt->job)) {
                pr_jobs_push(out, &jobs->items[i]);
            }
        }
        if (out->len == 0) {
            struct buf names;
            buf_init(&names, alloc_heap());
            pr_quote(opt->job, &names);
            buf_put(&names, STR("; there are: "));
            for (size_t i = 0; i < jobs->len; i++) {
                if (i > 0) {
                    buf_put(&names, STR(", "));
                }
                buf_put(&names, buf_str(&jobs->items[i].name));
            }
            pr_fail(err, pr_other, "no job named %.*s", (int)names.len, names.ptr);
            buf_drop(&names);
            return status_failed;
        }
        return status_ok;
    }
    for (size_t i = 0; i < jobs->len && !opt->follow; i++) {
        str st = buf_str(&jobs->items[i].status);
        if (str_eq(st, STR("running")) || str_eq(st, STR("failure"))) {
            pr_jobs_push(out, &jobs->items[i]);
        }
    }
    if (out->len == 0) {
        for (size_t i = 0; i < jobs->len; i++) {
            pr_jobs_push(out, &jobs->items[i]);
        }
    }
    return status_ok;
}

enum status pr_chosen(const struct forgejo_job_list *jobs, const struct pr_log_target *t,
                      const struct pr_log_options *opt, struct pr_jobs *out, struct pr_error *err) {
    if (opt->step >= 0) {
        return pr_named(jobs, t, opt, out, err);
    }
    struct pr_jobs picked = {0};
    enum status s = pr_named(jobs, t, opt, &picked, err);
    if (s == status_ok) {
        pr_with_called(&picked, jobs, out);
    }
    pr_jobs_drop(&picked);
    return s;
}

// A log's lines, each after before, to w.
static void pr_write_lines(struct pr_out w, str raw, str before) {
    struct forgejo_strings lines = {0};
    pr_log_lines(raw, &lines);
    for (size_t i = 0; i < lines.len; i++) {
        w.write(w.context, before);
        w.write(w.context, buf_str(&lines.items[i]));
        w.write(w.context, STR("\n"));
    }
    forgejo_list_drop(&decl_string, &lines);
}

bool pr_settled(const struct pr_jobs *picked, const struct forgejo_job_list *all) {
    bool stopped = false;
    for (size_t i = 0; i < all->len && !stopped; i++) {
        str st = buf_str(&all->items[i].status);
        stopped = str_eq(st, STR("failure")) || str_eq(st, STR("cancelled"));
    }
    for (size_t i = 0; i < picked->len; i++) {
        str st = buf_str(&picked->items[i]->status);
        if (str_eq(st, STR("running")) || str_eq(st, STR("waiting")) || (str_eq(st, STR("blocked")) && !stopped)) {
            return false;
        }
    }
    return true;
}

enum status pr_follow_verdict(const struct pr_jobs *picked, struct pr_error *err) {
    struct buf bad;
    buf_init(&bad, alloc_heap());
    for (size_t i = 0; i < picked->len; i++) {
        const struct forgejo_job *j = picked->items[i];
        str st = buf_str(&j->status);
        if (!str_eq(st, STR("success")) && !str_eq(st, STR("skipped"))) {
            buf_format(&bad, "%s%.*s %.*s", bad.len > 0 ? ", " : "", (int)j->name.len, j->name.ptr, (int)st.len,
                       st.ptr);
        }
    }
    enum status s = status_ok;
    if (bad.len > 0) {
        pr_fail_not_green(err);
        pr_then(err, ": %.*s", (int)bad.len, bad.ptr);
        s = status_failed;
    }
    buf_drop(&bad);
    return s;
}

// How far a job's log has been printed.
struct pr_cursor {
    int64_t job;
    int64_t task;
    int64_t offset;
};

// Prints what j's log has gained past at, whole lines only: a line still being written is read next
// time. A re-run is a new task with a new log.
STATUS static enum status pr_next_lines(struct forgejo_client *c, str repo, const struct forgejo_job *j,
                                        struct pr_cursor *at, struct pr_out w, str before, struct pr_error *err) {
    if (j->task_id != at->task) {
        at->task = j->task_id;
        at->offset = 0;
    }
    struct buf raw;
    buf_init(&raw, alloc_heap());
    struct forgejo_error ferr;
    enum status s = forgejo_job_log(c, repo, j->id, at->offset, &raw, &ferr);
    if (s != status_ok && ferr.kind == forgejo_no_log) {
        s = status_ok;
    } else if (s != status_ok) {
        pr_fail_forgejo(err, &ferr);
    } else {
        size_t end = raw.len;
        while (end > 0 && raw.ptr[end - 1] != '\n') {
            end--;
        }
        at->offset += (int64_t)end;
        pr_write_lines(w, str_slice(buf_str(&raw), 0, end), before);
    }
    buf_drop(&raw);
    return s;
}

// The cursor of job id, made at its start when there is none.
static struct pr_cursor *pr_cursor_of(struct pr_cursor **cursors, size_t *count, size_t *cap, int64_t id) {
    for (size_t k = 0; k < *count; k++) {
        if ((*cursors)[k].job == id) {
            return &(*cursors)[k];
        }
    }
    if (*count == *cap) {
        size_t grown = *cap == 0 ? 8 : *cap * 2;
        *cursors = *cursors == nullptr ? ALLOC(alloc_heap(), struct pr_cursor, grown)
                                       : ALLOC_RESIZE(alloc_heap(), *cursors, *cap, grown);
        *cap = grown;
    }
    struct pr_cursor *at = &(*cursors)[(*count)++];
    *at = (struct pr_cursor){.job = id};
    return at;
}

// A follow: where each job's log was read to, and how it ended.
struct pr_following {
    struct forgejo_client *c;
    const struct pr_log_target *t;
    const struct pr_runs *runs;
    const struct pr_log_options *opt;
    struct pr_out w;
    struct pr_error *err;
    struct pr_cursor *cursors;
    size_t cursor_count;
    size_t cursor_cap;
    struct buf before;
    enum status s; // a failed read, or the settled jobs' verdict
};

// One look: the new lines of each chosen job; done once they have settled.
static enum retry_try pr_follow_look(void *context, uint32_t attempt, struct error *err) {
    (void)attempt;
    struct pr_following *f = context;
    str repo = buf_str(&f->t->repo);
    struct forgejo_job_list all = {0};
    struct pr_jobs picked = {0};
    f->s = pr_list_jobs(f->c, repo, f->runs, &all, f->err);
    if (f->s == status_ok) {
        f->s = pr_chosen(&all, f->t, f->opt, &picked, f->err);
    }
    // The list comes before the reads, so a job it calls finished has shown its last line.
    for (size_t i = 0; i < picked.len && f->s == status_ok; i++) {
        const struct forgejo_job *j = picked.items[i];
        struct pr_cursor *at = pr_cursor_of(&f->cursors, &f->cursor_count, &f->cursor_cap, j->id);
        buf_clear(&f->before);
        if (picked.len > 1) {
            buf_format(&f->before, "[%.*s] ", (int)j->name.len, j->name.ptr);
        }
        f->s = pr_next_lines(f->c, repo, j, at, f->w, buf_str(&f->before), f->err);
    }
    enum retry_try said = retry_again;
    if (f->s != status_ok) {
        said = retry_refused;
    } else if (pr_settled(&picked, &all)) {
        f->s = pr_follow_verdict(&picked, f->err);
        said = retry_done;
    } else {
        error_set(err, "a job is still running");
    }
    pr_jobs_drop(&picked);
    forgejo_list_drop(&forgejo_job_decl, &all);
    return said;
}

STATUS static enum status pr_follow(struct forgejo_client *c, const struct pr_log_target *t,
                                    const struct pr_runs *runs, const struct pr_log_options *opt, struct pr_out w,
                                    struct pr_error *err) {
    struct pr_following f = {.c = c, .t = t, .runs = runs, .opt = opt, .w = w, .err = err};
    buf_init(&f.before, alloc_heap());
    // Forgejo tells nothing when a log grows, so each look is one of ix/retry's tries at a steady
    // pace, until the jobs settle or the time is up (a timeout of 0: one look).
    uint64_t every = pr_follow_every_ms;
    const struct retry_plan plan = {.what = STR("the jobs"),
                                    .limit_ms = opt->timeout_ms,
                                    .tries = opt->timeout_ms == 0 ? 1 : 0,
                                    .first_pause_ms = every != 0 ? every : 1,
                                    .steady = true};
    struct error ignored;
    if (retry_run(&plan, nullptr, pr_follow_look, &f, &ignored) != status_ok && f.s == status_ok) {
        pr_fail(err, pr_other, "timed out after %lldm with a job still running",
                (long long)(opt->timeout_ms / 60000));
        f.s = status_failed;
    }
    buf_drop(&f.before);
    if (f.cursors != nullptr) {
        ALLOC_DROP(alloc_heap(), f.cursors, f.cursor_cap);
    }
    return f.s;
}

// One picked job's log, as a read prints it.
STATUS static enum status pr_job_lines(struct forgejo_client *c, str repo, const struct forgejo_job *j,
                                       const struct pr_log_options *opt, struct pr_out w, struct pr_error *err) {
    struct buf raw;
    buf_init(&raw, alloc_heap());
    struct forgejo_error ferr;
    enum status s = status_ok;
    if (opt->attempt > 0) {
        s = forgejo_attempt_log(c, repo, j->id, opt->attempt, opt->step, &raw, &ferr);
    } else if (opt->step >= 0) {
        s = forgejo_step_log(c, repo, j->id, opt->step, &raw, &ferr);
    } else {
        s = forgejo_job_log(c, repo, j->id, 0, &raw, &ferr);
    }
    if (s != status_ok && ferr.kind == forgejo_no_log) {
        struct buf line;
        buf_init(&line, alloc_heap());
        pr_no_log_reason(j, forgejo_error_text(&ferr), &line);
        pr_say(w, "%.*s\n", (int)line.len, line.ptr);
        buf_drop(&line);
        s = status_ok;
    } else if (s != status_ok) {
        pr_fail_forgejo(err, &ferr);
    } else {
        pr_write_lines(w, buf_str(&raw), STR(""));
    }
    buf_drop(&raw);
    return s;
}

enum status pr_logs_on(struct forgejo_client *c, const struct pr_log_target *t, const struct pr_log_options *opt,
                       struct pr_out w, struct pr_error *err) {
    struct pr_runs runs = {0};
    if (pr_target_runs(c, t, &runs, err) != status_ok) {
        pr_runs_drop(&runs);
        return status_failed;
    }
    if (opt->follow) {
        enum status s = pr_follow(c, t, &runs, opt, w, err);
        pr_runs_drop(&runs);
        return s;
    }
    str repo = buf_str(&t->repo);
    struct forgejo_job_list jobs = {0};
    struct pr_jobs picked = {0};
    enum status s = pr_list_jobs(c, repo, &runs, &jobs, err);
    pr_runs_drop(&runs);
    if (s == status_ok) {
        s = pr_chosen(&jobs, t, opt, &picked, err);
    }
    if (s == status_ok && opt->step >= 0 && picked.len != 1) {
        pr_fail(err, pr_other, "--step is one job's: name one of the %zu", picked.len);
        s = status_failed;
    }
    struct pr_skip_reader skips;
    pr_skip_reader_init(&skips, c);
    for (size_t i = 0; i < picked.len && s == status_ok; i++) {
        const struct forgejo_job *j = picked.items[i];
        pr_say(w, "== %.*s (%.*s)\n", (int)j->name.len, j->name.ptr, (int)j->status.len, j->status.ptr);
        if (str_eq(buf_str(&j->status), STR("skipped"))) {
            // Forgejo never started it, so there is no log to ask for.
            struct buf line;
            buf_init(&line, alloc_heap());
            pr_skip_reason(&skips, repo, j, &jobs, &line);
            pr_say(w, "%.*s\n", (int)line.len, line.ptr);
            buf_drop(&line);
            continue;
        }
        s = pr_job_lines(c, repo, j, opt, w, err);
    }
    pr_skip_reader_drop(&skips);
    pr_jobs_drop(&picked);
    forgejo_list_drop(&forgejo_job_decl, &jobs);
    return s;
}

enum status pr_logs(const struct pr_log_target *t, const struct pr_log_options *opt, struct pr_out w,
                    struct pr_error *err) {
    struct forgejo_client *c = nullptr;
    if (pr_client(&c, err) != status_ok) {
        return status_failed;
    }
    enum status s = pr_logs_on(c, t, opt, w, err);
    forgejo_client_free(c);
    return s;
}
