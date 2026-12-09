// A failed check's log, cut to what says why (logs.go's failure lines): the failing step's log, or
// the end of the job's when no step failed, its lines that name an error kept with the ones after
// them and the log's last lines.
#include "internal.h"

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

void pr_plain_needs(const struct forgejo_job *j, struct forgejo_strings *out) {
    for (size_t i = 0; i < j->needs.len; i++) {
        str n = buf_str(&j->needs.items[i]);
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
        pr_plain_needs(j, &names);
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
