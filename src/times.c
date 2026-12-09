// Where a run's time went (times.go; AHT-247): each job's wait for a runner, its own run and its
// steps, from the start and stop Forgejo records on every step. A job has no times of its own in
// Forgejo's API; its steps do, the first ("Set up job") starting when a runner takes it and the last
// ("Complete job") stopping when it ends.
#include "internal.h"

#include <stdlib.h>

// A run to time and which commit of the pull request it ran on.
struct pr_timed_run {
    int64_t number;
    struct buf on;
};

static int pr_compare_numbers(const void *a, const void *b) {
    int64_t x = *(const int64_t *)a;
    int64_t y = *(const int64_t *)b;
    return (x > y) - (x < y);
}

// Adds the runs sha's statuses name, in order, each as "<on> <short sha>".
STATUS static enum status pr_add_runs(struct forgejo_client *c, str repo, str sha, const char *on,
                                      struct pr_timed_run **runs, size_t *count, size_t *cap, struct pr_error *err) {
    struct forgejo_status_list statuses = {0};
    struct forgejo_error ferr;
    if (forgejo_statuses(c, repo, sha, &statuses, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        forgejo_list_drop(&forgejo_status_decl, &statuses);
        return status_failed;
    }
    struct pr_runs numbers = {0};
    for (size_t i = 0; i < statuses.len; i++) {
        int64_t n = pr_run_number(&statuses.items[i]);
        if (n != 0 && !pr_runs_has(&numbers, n)) {
            pr_runs_push(&numbers, n);
        }
    }
    forgejo_list_drop(&forgejo_status_decl, &statuses);
    if (numbers.len > 0) {
        qsort(numbers.items, numbers.len, sizeof numbers.items[0], pr_compare_numbers);
    }
    for (size_t i = 0; i < numbers.len; i++) {
        if (*count == *cap) {
            size_t grown = *cap == 0 ? 8 : *cap * 2;
            *runs = *runs == nullptr ? ALLOC(alloc_heap(), struct pr_timed_run, grown)
                                     : ALLOC_RESIZE(alloc_heap(), *runs, *cap, grown);
            *cap = grown;
        }
        struct pr_timed_run *r = &(*runs)[(*count)++];
        r->number = numbers.items[i];
        buf_init(&r->on, alloc_heap());
        str s = pr_short(sha);
        buf_format(&r->on, "%s %.*s", on, (int)s.len, s.ptr);
    }
    pr_runs_drop(&numbers);
    return status_ok;
}

// The runs t covers: a run named by its URL, or a pull request's head runs and, once it merged,
// the release runs on its merge commit, which pull-request logs does not reach by the pull request.
STATUS static enum status pr_times_runs(struct forgejo_client *c, const struct pr_log_target *t,
                                        struct pr_timed_run **runs, size_t *count, size_t *cap,
                                        struct pr_error *err) {
    if (t->run != 0) {
        *cap = 1;
        *runs = ALLOC(alloc_heap(), struct pr_timed_run, 1);
        (*runs)[0].number = t->run;
        buf_init(&(*runs)[0].on, alloc_heap());
        *count = 1;
        return status_ok;
    }
    str repo = buf_str(&t->repo);
    struct forgejo_pr p = {0};
    struct forgejo_error ferr;
    enum status s = forgejo_pr(c, repo, t->pr.number, &p, &ferr);
    if (s != status_ok) {
        pr_fail_forgejo(err, &ferr);
    } else {
        s = pr_add_runs(c, repo, buf_str(&p.head.sha), "the head", runs, count, cap, err);
    }
    if (s == status_ok && p.merged && p.merge_commit_sha.len > 0) {
        s = pr_add_runs(c, repo, buf_str(&p.merge_commit_sha), "the merge commit", runs, count, cap, err);
    }
    if (s == status_ok && *count == 0) {
        struct buf name;
        buf_init(&name, alloc_heap());
        pr_ref_text(&t->pr, &name);
        str sha = pr_short(buf_str(&p.head.sha));
        pr_fail(err, pr_other, "no run has reported on %.*s, the head of %.*s", (int)sha.len, sha.ptr,
                (int)name.len, name.ptr);
        buf_drop(&name);
        s = status_failed;
    }
    decl_drop(&forgejo_pr_decl, &p);
    return s;
}

void pr_job_span(const struct forgejo_job *j, int64_t *started, int64_t *stopped) {
    *started = PR_NO_TIME;
    *stopped = PR_NO_TIME;
    for (size_t i = 0; i < j->steps.len; i++) {
        bool ok = false;
        int64_t at = pr_forgejo_time(buf_str(&j->steps.items[i].started), &ok);
        if (ok && (*started == PR_NO_TIME || at < *started)) {
            *started = at;
        }
        at = pr_forgejo_time(buf_str(&j->steps.items[i].stopped), &ok);
        if (ok && at > *stopped) {
            *stopped = at;
        }
    }
}

bool pr_needed_by(str name, str need) {
    str rest;
    return str_eq(name, need) || (pr_strip_prefix(name, need, &rest) && str_starts_with(rest, STR(" (")));
}

int64_t pr_ready_at(const struct pr_timed_job *jobs, size_t count, size_t i, int64_t created, size_t depth) {
    if (depth > count) {
        return PR_NO_TIME; // a cycle, which Forgejo would refuse to run
    }
    int64_t ready = created;
    bool unknown = false;
    struct forgejo_strings needs = {0};
    pr_plain_needs(jobs[i].job.needs.items, jobs[i].job.needs.len, &needs);
    for (size_t n = 0; n < needs.len && !unknown; n++) {
        bool found = false;
        for (size_t k = 0; k < count; k++) {
            const struct pr_timed_job *o = &jobs[k];
            if (!pr_needed_by(buf_str(&o->job.name), buf_str(&needs.items[n]))) {
                continue;
            }
            found = true;
            int64_t done = str_eq(buf_str(&o->job.status), STR("skipped"))
                               ? pr_ready_at(jobs, count, k, created, depth + 1)
                               : o->stopped;
            if (done == PR_NO_TIME) {
                unknown = true;
                break;
            }
            if (done > ready) {
                ready = done;
            }
        }
        if (!found) {
            unknown = true;
        }
    }
    forgejo_list_drop(&decl_string, &needs);
    return unknown ? PR_NO_TIME : ready;
}

void pr_shown_name(str name, struct buf *out) {
    enum { most = 48 };
    size_t runes = 0;
    size_t cut = name.len;
    for (size_t i = 0; i < name.len; i++) {
        if (((unsigned char)name.ptr[i] & 0xC0U) != 0x80U) {
            if (runes == most - 1) {
                cut = i;
            }
            runes++;
        }
    }
    if (runes > most) {
        buf_put(out, str_slice(name, 0, cut));
        buf_put(out, STR("…"));
        return;
    }
    buf_put(out, name);
}

bool pr_unfinished(str status) {
    return str_eq(status, STR("running")) || str_eq(status, STR("waiting")) || str_eq(status, STR("blocked"));
}

void pr_so_far(int64_t d, struct buf *out) {
    pr_took(d, out);
    buf_put(out, STR(" so far"));
}

void pr_timed_jobs_drop(struct pr_timed_job *jobs, size_t count) {
    for (size_t i = 0; i < count; i++) {
        decl_drop(&forgejo_job_decl, &jobs[i].job);
    }
    if (jobs != nullptr) {
        ALLOC_DROP(alloc_heap(), jobs, count + 1);
    }
}

// A job's outputs, as its task set them (FORGEJO-75), a line each by name, as "deliver output
// delivered: published v1.2.3". They follow the table rather than sit in it, so a long value widens
// none of its columns; a line break in a value is written as \n, so each output stays on its line.
static void pr_job_outputs(const struct forgejo_job *j, struct forgejo_strings *out) {
    if (!j->outputs.some) {
        return;
    }
    for (size_t i = 0; i < j->outputs.value.len; i++) {
        struct buf *line = DECL_PUSH(*out, alloc_heap());
        buf_init(line, alloc_heap());
        buf_put(line, STR("  "));
        pr_shown_name(buf_str(&j->name), line);
        str k = buf_str(&j->outputs.value.items[i].key);
        str v = buf_str(&j->outputs.value.items[i].value);
        buf_format(line, " output %.*s: ", (int)k.len, k.ptr);
        for (size_t c = 0; c < v.len; c++) {
            if (v.ptr[c] == '\n') {
                buf_put(line, STR("\\n"));
            } else {
                buf_put_byte(line, v.ptr[c]);
            }
        }
    }
}

// Whether a's start is before b's, an unstarted job last.
static bool pr_starts_before(const struct pr_timed_job *a, const struct pr_timed_job *b) {
    if (a->started == PR_NO_TIME) {
        return false;
    }
    return b->started == PR_NO_TIME || a->started < b->started;
}

STATUS enum status pr_timed_jobs(struct forgejo_client *c, str repo, struct forgejo_job_list *listed,
                                 bool (*wanted)(void *context, const struct forgejo_job *j), void *context,
                                 struct pr_timed_job **out, size_t *count, struct pr_error *err) {
    struct forgejo_error ferr;
    *out = nullptr;
    *count = 0;
    struct pr_timed_job *jobs = ALLOC_ZEROED(alloc_heap(), struct pr_timed_job, listed->len + 1);
    enum status s = status_ok;
    size_t made = 0;
    for (size_t i = 0; i < listed->len; i++) {
        struct pr_timed_job *j = &jobs[made++];
        j->job = listed->items[i];
        listed->items[i] = (struct forgejo_job){0};
        if (s == status_ok && j->job.task_id != 0 && (wanted == nullptr || wanted(context, &j->job))) {
            struct forgejo_job full = {0};
            if (forgejo_job(c, repo, j->job.id, &full, &ferr) != status_ok) {
                pr_fail_forgejo(err, &ferr);
                decl_drop(&forgejo_job_decl, &full);
                s = status_failed;
            } else {
                decl_drop(&forgejo_job_decl, &j->job);
                j->job = full;
            }
        }
        pr_job_span(&j->job, &j->started, &j->stopped);
        if (pr_unfinished(buf_str(&j->job.status))) {
            // Its finished steps' stops are not its own: it hasn't stopped.
            j->stopped = PR_NO_TIME;
        }
    }
    forgejo_list_drop(&forgejo_job_decl, listed);
    if (s != status_ok) {
        pr_timed_jobs_drop(jobs, made);
        return s;
    }
    *out = jobs;
    *count = made;
    return status_ok;
}

STATUS static enum status pr_time_run(struct forgejo_client *c, str repo, const struct pr_timed_run *r,
                                      int64_t index, str name, int64_t now, struct pr_out w, struct pr_error *err) {
    struct forgejo_run run = {0};
    struct forgejo_error ferr;
    if (forgejo_run(c, repo, r->number, &run, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        decl_drop(&forgejo_run_decl, &run);
        return status_failed;
    }
    if (run.id == 0) {
        pr_fail(err, pr_other, "%.*s has no run %lld", (int)repo.len, repo.ptr, (long long)r->number);
        decl_drop(&forgejo_run_decl, &run);
        return status_failed;
    }
    struct forgejo_job_list listed = {0};
    if (forgejo_jobs(c, repo, run.id, &listed, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        forgejo_list_drop(&forgejo_job_decl, &listed);
        decl_drop(&forgejo_run_decl, &run);
        return status_failed;
    }
    struct pr_timed_job *jobs = nullptr;
    size_t count = 0;
    if (pr_timed_jobs(c, repo, &listed, nullptr, nullptr, &jobs, &count, err) != status_ok) {
        decl_drop(&forgejo_run_decl, &run);
        return status_failed;
    }
    bool ok = false;
    int64_t created = pr_forgejo_time(buf_str(&run.created), &ok);
    for (size_t i = 0; i < count; i++) {
        jobs[i].ready = pr_ready_at(jobs, count, i, created, 0);
    }
    // A stable sort by start, as the Rust's sort_by.
    for (size_t i = 1; i < count; i++) {
        struct pr_timed_job moving = jobs[i];
        size_t k = i;
        while (k > 0 && pr_starts_before(&moving, &jobs[k - 1])) {
            jobs[k] = jobs[k - 1];
            k--;
        }
        jobs[k] = moving;
    }

    struct buf head;
    buf_init(&head, alloc_heap());
    buf_format(&head, "run %lld", (long long)r->number);
    if (run.workflow.len > 0) {
        buf_format(&head, " %.*s", (int)run.workflow.len, run.workflow.ptr);
    }
    if (r->on.len > 0) {
        buf_format(&head, " on %.*s", (int)r->on.len, r->on.ptr);
    }
    buf_format(&head, " (%.*s)", (int)run.status.len, run.status.ptr);
    if (created != PR_NO_TIME) {
        buf_put(&head, STR(": created "));
        pr_wall_clock(created, &head);
        int64_t end = pr_forgejo_time(buf_str(&run.stopped), &ok);
        if (ok && !pr_unfinished(buf_str(&run.status))) {
            buf_put(&head, STR(", over "));
            pr_wall_clock(end, &head);
            buf_put(&head, STR(", "));
            pr_took(end - created, &head);
        } else if (pr_unfinished(buf_str(&run.status))) {
            buf_put(&head, STR(", "));
            pr_so_far(now - created, &head);
        }
    }
    pr_say(w, "%.*s, https://" FORGEJO_HOST "/%.*s/actions/runs/%lld\n", (int)head.len, head.ptr, (int)repo.len,
           repo.ptr, (long long)r->number);
    buf_drop(&head);

    struct pr_table tw;
    pr_table_init(&tw);
    pr_table_say(&tw, "  job\tstatus\twaited\tran\tfrom\tto\t\n");
    struct forgejo_strings skipped = {0};
    struct forgejo_strings outputs = {0};
    struct buf waited;
    struct buf ran;
    struct buf from;
    struct buf to;
    struct buf shown;
    buf_init(&waited, alloc_heap());
    buf_init(&ran, alloc_heap());
    buf_init(&from, alloc_heap());
    buf_init(&to, alloc_heap());
    buf_init(&shown, alloc_heap());
    for (size_t i = 0; i < count; i++) {
        const struct pr_timed_job *j = &jobs[i];
        if (index >= 0) {
            int64_t at_run = 0;
            int64_t at_job = 0;
            if (!pr_job_url(buf_str(&j->job.html_url), &at_run, &at_job) || at_job != index) {
                continue;
            }
        }
        if (name.len > 0 && !str_eq(buf_str(&j->job.name), name)) {
            continue;
        }
        buf_clear(&shown);
        pr_shown_name(buf_str(&j->job.name), &shown);
        if (str_eq(buf_str(&j->job.status), STR("skipped"))) {
            *DECL_PUSH(skipped, alloc_heap()) = pr_buf_of(buf_str(&shown));
            continue;
        }
        pr_buf_set(&waited, STR("-"));
        pr_buf_set(&ran, STR("-"));
        pr_buf_set(&from, STR("-"));
        pr_buf_set(&to, STR("-"));
        if (j->started != PR_NO_TIME) {
            buf_clear(&from);
            pr_wall_clock(j->started, &from);
            if (j->ready != PR_NO_TIME) {
                buf_clear(&waited);
                pr_took(j->started - j->ready, &waited);
            }
        }
        if (j->stopped != PR_NO_TIME) {
            buf_clear(&to);
            pr_wall_clock(j->stopped, &to);
            if (j->started != PR_NO_TIME) {
                buf_clear(&ran);
                pr_took(j->stopped - j->started, &ran);
            }
        }
        if (pr_unfinished(buf_str(&j->job.status))) {
            if (j->started != PR_NO_TIME) {
                buf_clear(&ran);
                pr_so_far(now - j->started, &ran);
            } else if (j->ready != PR_NO_TIME) {
                buf_clear(&waited);
                pr_so_far(now - j->ready, &waited);
            }
        }
        pr_table_say(&tw, "  %.*s\t%.*s\t%.*s\t%.*s\t%.*s\t%.*s\t\n", (int)shown.len, shown.ptr,
                     (int)j->job.status.len, j->job.status.ptr, (int)waited.len, waited.ptr, (int)ran.len, ran.ptr,
                     (int)from.len, from.ptr, (int)to.len, to.ptr);
        pr_job_outputs(&j->job, &outputs);
        for (size_t k = 0; k < j->job.steps.len; k++) {
            const struct forgejo_step *st = &j->job.steps.items[k];
            if (str_eq(buf_str(&st->status), STR("skipped"))) {
                continue;
            }
            pr_buf_set(&ran, STR("-"));
            bool ok1 = false;
            bool ok2 = false;
            int64_t start = pr_forgejo_time(buf_str(&st->started), &ok1);
            int64_t stop = pr_forgejo_time(buf_str(&st->stopped), &ok2);
            if (ok1 && ok2) {
                buf_clear(&ran);
                pr_took(stop - start, &ran);
            } else if (ok1 && pr_unfinished(buf_str(&st->status))) {
                buf_clear(&ran);
                pr_so_far(now - start, &ran);
            }
            struct buf step;
            buf_init(&step, alloc_heap());
            buf_format(&step, "%lld %.*s", (long long)st->number, (int)st->name.len, st->name.ptr);
            buf_clear(&shown);
            pr_shown_name(buf_str(&step), &shown);
            buf_drop(&step);
            pr_table_say(&tw, "    %.*s\t%.*s\t\t%.*s\t\t\t\n", (int)shown.len, shown.ptr, (int)st->status.len,
                         st->status.ptr, (int)ran.len, ran.ptr);
        }
    }
    pr_table_flush(&tw, w);
    pr_table_drop(&tw);
    for (size_t i = 0; i < outputs.len; i++) {
        pr_say(w, "%.*s\n", (int)outputs.items[i].len, outputs.items[i].ptr);
    }
    if (skipped.len > 0) {
        pr_say(w, "  skipped: ");
        for (size_t i = 0; i < skipped.len; i++) {
            pr_say(w, "%s%.*s", i > 0 ? ", " : "", (int)skipped.items[i].len, skipped.items[i].ptr);
        }
        pr_say(w, "\n");
    }
    buf_drop(&shown);
    buf_drop(&to);
    buf_drop(&from);
    buf_drop(&ran);
    buf_drop(&waited);
    forgejo_list_drop(&decl_string, &outputs);
    forgejo_list_drop(&decl_string, &skipped);
    pr_timed_jobs_drop(jobs, count);
    decl_drop(&forgejo_run_decl, &run);
    return status_ok;
}

enum status pr_times_on(struct forgejo_client *c, const struct pr_log_target *t, str job, int64_t now,
                        struct pr_out w, struct pr_error *err) {
    struct pr_timed_run *runs = nullptr;
    size_t count = 0;
    size_t cap = 0;
    enum status s = pr_times_runs(c, t, &runs, &count, &cap, err);
    for (size_t i = 0; i < count && s == status_ok; i++) {
        if (i > 0) {
            pr_say(w, "\n");
        }
        s = pr_time_run(c, buf_str(&t->repo), &runs[i], t->job, job, now, w, err);
    }
    for (size_t i = 0; i < count; i++) {
        buf_drop(&runs[i].on);
    }
    if (runs != nullptr) {
        ALLOC_DROP(alloc_heap(), runs, cap);
    }
    return s;
}

enum status pr_times(const struct pr_log_target *t, str job, struct pr_out w, struct pr_error *err) {
    struct forgejo_client *c = nullptr;
    if (pr_client(&c, err) != status_ok) {
        return status_failed;
    }
    enum status s = pr_times_on(c, t, job, pr_now_ns(), w, err);
    forgejo_client_free(c);
    return s;
}
