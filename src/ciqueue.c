// Whose jobs are waiting on the home Forgejo (ciqueue.go; AGT-86): every waiting job in the token's
// organizations, grouped by repo and run, each run with its workflow, what started it and its
// title, each job with how long it has waited and the runner labels it needs, then the totals.
// Forgejo's list of an organization's jobs carries no times or titles, so each run with a waiting
// job is read once, and its jobs once when a waiting job needs others.
//
// The Rust reads eight runs at once; this reads them one after another, its errors joined the
// same way.
#include "internal.h"

#include <stdlib.h>

// One run with jobs waiting in it; ready[i] is when waiting job i could run: its run's creation,
// or the end of the last job it needs; PR_NO_TIME when that can't be told.
struct pr_queued_run {
    struct buf repo;
    int64_t number;
    struct forgejo_run run;
    struct forgejo_runner_job_list waiting;
    int64_t *ready;
    size_t ready_len;
};

static void pr_queued_run_drop(struct pr_queued_run *r) {
    buf_drop(&r->repo);
    decl_drop(&forgejo_run_decl, &r->run);
    forgejo_list_drop(&forgejo_runner_job_decl, &r->waiting);
    if (r->ready != nullptr) {
        ALLOC_DROP(alloc_heap(), r->ready, r->ready_len);
    }
}

static bool pr_wanted_need(void *context, const struct forgejo_job *j) {
    const struct forgejo_strings *needed = context;
    for (size_t i = 0; i < needed->len; i++) {
        if (pr_needed_by(buf_str(&j->name), buf_str(&needed->items[i]))) {
            return true;
        }
    }
    return false;
}

// Fills in the run and when each of its waiting jobs became ready to run.
STATUS static enum status pr_queued_read(struct forgejo_client *c, struct pr_queued_run *r, struct pr_error *err) {
    str repo = buf_str(&r->repo);
    struct forgejo_error ferr;
    if (forgejo_run(c, repo, r->number, &r->run, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        pr_wrap(err, "%.*s run %lld: ", (int)repo.len, repo.ptr, (long long)r->number);
        return status_failed;
    }
    bool ok = false;
    int64_t created = pr_forgejo_time(buf_str(&r->run.created), &ok);
    r->ready_len = r->waiting.len;
    r->ready = ALLOC(alloc_heap(), int64_t, r->ready_len);
    bool needy = false;
    for (size_t i = 0; i < r->waiting.len; i++) {
        r->ready[i] = created;
        needy = needy || r->waiting.items[i].needs.len > 0;
    }
    if (!needy || r->run.id == 0) {
        return status_ok;
    }
    // A job that needs others became ready when the last of them stopped, which only the needed
    // jobs' steps record.
    struct forgejo_job_list listed = {0};
    if (forgejo_jobs(c, repo, r->run.id, &listed, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        pr_wrap(err, "%.*s run %lld's jobs: ", (int)repo.len, repo.ptr, (long long)r->number);
        forgejo_list_drop(&forgejo_job_decl, &listed);
        return status_failed;
    }
    struct forgejo_strings needed = {0};
    for (size_t i = 0; i < r->waiting.len; i++) {
        struct forgejo_strings plain = {0};
        pr_plain_needs(r->waiting.items[i].needs.items, r->waiting.items[i].needs.len, &plain);
        for (size_t k = 0; k < plain.len; k++) {
            bool held = false;
            for (size_t n = 0; n < needed.len && !held; n++) {
                held = str_eq(buf_str(&needed.items[n]), buf_str(&plain.items[k]));
            }
            if (!held) {
                *DECL_PUSH(needed, alloc_heap()) = pr_buf_of(buf_str(&plain.items[k]));
            }
        }
        forgejo_list_drop(&decl_string, &plain);
    }
    struct pr_timed_job *jobs = nullptr;
    size_t count = 0;
    enum status s = pr_timed_jobs(c, repo, &listed, pr_wanted_need, &needed, &jobs, &count, err);
    forgejo_list_drop(&decl_string, &needed);
    if (s != status_ok) {
        return s;
    }
    for (size_t i = 0; i < count; i++) {
        for (size_t k = 0; k < r->waiting.len; k++) {
            if (r->waiting.items[k].id == jobs[i].job.id) {
                r->ready[k] = pr_ready_at(jobs, count, i, created, 0);
            }
        }
    }
    pr_timed_jobs_drop(jobs, count);
    return status_ok;
}

// When the longest-waiting job became ready, PR_NO_TIME when none can be told.
static int64_t pr_oldest(const struct pr_queued_run *r) {
    int64_t at = PR_NO_TIME;
    for (size_t i = 0; i < r->ready_len; i++) {
        int64_t t = r->ready[i];
        if (t != PR_NO_TIME && (at == PR_NO_TIME || t < at)) {
            at = t;
        }
    }
    return at;
}

// The labels a job's runs-on names, or says it names none; appended.
static void pr_runs_on_text(const struct buf *runs_on, size_t count, struct buf *out) {
    if (count == 0) {
        buf_put(out, STR("no runner labels (no runner will take it)"));
        return;
    }
    for (size_t i = 0; i < count; i++) {
        if (i > 0) {
            buf_put(out, STR(", "));
        }
        buf_put(out, buf_str(&runs_on[i]));
    }
}

// A run's line: its number, workflow, what started it on which ref, its title, when it was
// created and its page; appended.
static void pr_run_heading(const struct pr_queued_run *r, struct buf *out) {
    const struct forgejo_run *run = &r->run;
    buf_format(out, "run %lld", (long long)r->number);
    if (run->workflow.len > 0) {
        buf_format(out, " %.*s", (int)run->workflow.len, run->workflow.ptr);
    }
    if (run->trigger.len > 0 || run->ref.len > 0) {
        buf_put(out, STR(" ("));
        buf_put(out, buf_str(&run->trigger));
        if (run->ref.len > 0) {
            buf_format(out, "%son %.*s", run->trigger.len > 0 ? " " : "", (int)run->ref.len, run->ref.ptr);
        }
        buf_put(out, STR(")"));
    }
    if (run->title.len > 0) {
        buf_put(out, STR(": "));
        pr_quote(buf_str(&run->title), out);
    }
    bool ok = false;
    int64_t created = pr_forgejo_time(buf_str(&run->created), &ok);
    if (ok) {
        buf_put(out, STR(", created "));
        pr_wall_clock(created, out);
    }
    buf_format(out, ", https://" FORGEJO_HOST "/%.*s/actions/runs/%lld", (int)r->repo.len, r->repo.ptr,
               (long long)r->number);
}

// A repo's runs and how many jobs wait in them.
struct pr_repo_jobs {
    str name;
    size_t *runs;
    size_t run_count;
    int64_t jobs;
};

// A label set and how many waiting jobs need it.
struct pr_label_count {
    struct buf text;
    int64_t count;
};

static int pr_bytes_order(str a, str b) {
    size_t n = a.len < b.len ? a.len : b.len;
    for (size_t i = 0; i < n; i++) {
        if (a.ptr[i] != b.ptr[i]) {
            return (unsigned char)a.ptr[i] < (unsigned char)b.ptr[i] ? -1 : 1;
        }
    }
    return (a.len > b.len) - (a.len < b.len);
}

static int pr_repo_order(const void *x, const void *y) {
    const struct pr_repo_jobs *a = x;
    const struct pr_repo_jobs *b = y;
    if (a->jobs != b->jobs) {
        return a->jobs > b->jobs ? -1 : 1;
    }
    return pr_bytes_order(a->name, b->name);
}

static int pr_label_order(const void *x, const void *y) {
    const struct pr_label_count *a = x;
    const struct pr_label_count *b = y;
    if (a->count != b->count) {
        return a->count > b->count ? -1 : 1;
    }
    return pr_bytes_order(buf_str(&a->text), buf_str(&b->text));
}

// Whether run a goes before run b: the longest waiting first, those that can't tell last by number.
static bool pr_run_before(const struct pr_queued_run *a, const struct pr_queued_run *b) {
    int64_t x = pr_oldest(a);
    int64_t y = pr_oldest(b);
    if (x == PR_NO_TIME && y == PR_NO_TIME) {
        return a->number < b->number;
    }
    if (x == PR_NO_TIME || y == PR_NO_TIME) {
        return y == PR_NO_TIME;
    }
    return x < y;
}

// Prints the totals, then each repo with the most waiting jobs first, its runs longest-waiting
// first, and each run's waiting jobs.
static void pr_write_queue(const struct pr_queued_run *runs, size_t count, int64_t running, int64_t now,
                           struct pr_out w) {
    struct pr_repo_jobs *repos = ALLOC_ZEROED(alloc_heap(), struct pr_repo_jobs, count);
    size_t repo_count = 0;
    struct pr_label_count *labels = ALLOC_ZEROED(alloc_heap(), struct pr_label_count, 4);
    size_t label_count = 0;
    size_t label_cap = 4;
    size_t total = 0;
    struct buf text;
    buf_init(&text, alloc_heap());
    for (size_t k = 0; k < count; k++) {
        const struct pr_queued_run *r = &runs[k];
        size_t i = 0;
        while (i < repo_count && !str_eq(repos[i].name, buf_str(&r->repo))) {
            i++;
        }
        if (i == repo_count) {
            repos[i].name = buf_str(&r->repo);
            repos[i].runs = ALLOC(alloc_heap(), size_t, count);
            repo_count++;
        }
        repos[i].runs[repos[i].run_count++] = k;
        repos[i].jobs += (int64_t)r->waiting.len;
        total += r->waiting.len;
        for (size_t j = 0; j < r->waiting.len; j++) {
            buf_clear(&text);
            pr_runs_on_text(r->waiting.items[j].runs_on.items, r->waiting.items[j].runs_on.len, &text);
            size_t l = 0;
            while (l < label_count && !str_eq(buf_str(&labels[l].text), buf_str(&text))) {
                l++;
            }
            if (l == label_count) {
                if (label_count == label_cap) {
                    labels = ALLOC_RESIZE(alloc_heap(), labels, label_cap, label_cap * 2);
                    label_cap *= 2;
                }
                labels[l] = (struct pr_label_count){.text = pr_buf_of(buf_str(&text))};
                label_count++;
            }
            labels[l].count++;
        }
    }
    qsort(repos, repo_count, sizeof repos[0], pr_repo_order);
    qsort(labels, label_count, sizeof labels[0], pr_label_order);
    pr_say(w, "%zu jobs waiting for a runner, in %zu runs of %zu repos; %lld running\n", total, count, repo_count,
           (long long)running);
    for (size_t l = 0; l < label_count; l++) {
        pr_say(w, "  %lld need %.*s\n", (long long)labels[l].count, (int)labels[l].text.len, labels[l].text.ptr);
    }
    struct buf line;
    struct buf shown;
    buf_init(&line, alloc_heap());
    buf_init(&shown, alloc_heap());
    for (size_t p = 0; p < repo_count; p++) {
        struct pr_repo_jobs *rj = &repos[p];
        pr_say(w, "\n%.*s: %lld waiting\n", (int)rj->name.len, rj->name.ptr, (long long)rj->jobs);
        // A stable sort, as the Rust's sort_by.
        for (size_t i = 1; i < rj->run_count; i++) {
            size_t moving = rj->runs[i];
            size_t k = i;
            while (k > 0 && pr_run_before(&runs[moving], &runs[rj->runs[k - 1]])) {
                rj->runs[k] = rj->runs[k - 1];
                k--;
            }
            rj->runs[k] = moving;
        }
        for (size_t i = 0; i < rj->run_count; i++) {
            const struct pr_queued_run *r = &runs[rj->runs[i]];
            buf_clear(&line);
            pr_run_heading(r, &line);
            pr_say(w, "  %.*s\n", (int)line.len, line.ptr);
            struct pr_table tw;
            pr_table_init(&tw);
            for (size_t j = 0; j < r->waiting.len; j++) {
                const struct forgejo_runner_job *job = &r->waiting.items[j];
                buf_clear(&line);
                if (j < r->ready_len && r->ready[j] != PR_NO_TIME) {
                    buf_put(&line, STR("waited "));
                    pr_took(now - r->ready[j], &line);
                } else {
                    buf_put(&line, STR("-"));
                }
                buf_clear(&shown);
                pr_shown_name(buf_str(&job->name), &shown);
                buf_clear(&text);
                pr_runs_on_text(job->runs_on.items, job->runs_on.len, &text);
                pr_table_say(&tw, "    %.*s\t%.*s\tneeds %.*s\t\n", (int)shown.len, shown.ptr, (int)line.len, line.ptr,
                             (int)text.len, text.ptr);
            }
            pr_table_flush(&tw, w);
            pr_table_drop(&tw);
        }
    }
    buf_drop(&shown);
    buf_drop(&line);
    buf_drop(&text);
    for (size_t l = 0; l < label_count; l++) {
        buf_drop(&labels[l].text);
    }
    ALLOC_DROP(alloc_heap(), labels, label_cap);
    for (size_t p = 0; p < repo_count; p++) {
        ALLOC_DROP(alloc_heap(), repos[p].runs, count);
    }
    ALLOC_DROP(alloc_heap(), repos, count);
}

enum status pr_ci_queue_on(struct forgejo_client *c, int64_t now, struct pr_out w, struct pr_error *err) {
    struct forgejo_strings orgs = {0};
    struct forgejo_error ferr;
    if (forgejo_orgs(c, &orgs, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        forgejo_list_drop(&decl_string, &orgs);
        return status_failed;
    }
    struct pr_queued_run *runs = nullptr;
    size_t count = 0;
    size_t cap = 0;
    int64_t running = 0;
    enum status s = status_ok;
    for (size_t o = 0; o < orgs.len && s == status_ok; o++) {
        str org = buf_str(&orgs.items[o]);
        struct forgejo_runner_job_list jobs = {0};
        if (forgejo_runner_jobs(c, org, &jobs, &ferr) != status_ok) {
            pr_fail_forgejo(err, &ferr);
            pr_wrap(err, "%.*s's jobs: ", (int)org.len, org.ptr);
            s = status_failed;
        }
        for (size_t i = 0; i < jobs.len && s == status_ok; i++) {
            struct forgejo_runner_job *j = &jobs.items[i];
            if (str_eq(buf_str(&j->status), STR("running"))) {
                running++;
            }
            if (!str_eq(buf_str(&j->status), STR("waiting"))) {
                continue;
            }
            str repo;
            int64_t n = 0;
            int64_t job = 0;
            if (!pr_run_url(buf_str(&j->html_url), &repo, &n, &job)) {
                struct buf quoted;
                buf_init(&quoted, alloc_heap());
                pr_quote(buf_str(&j->html_url), &quoted);
                pr_fail(err, pr_other, "job %lld's page %.*s names no run", (long long)j->id, (int)quoted.len,
                        quoted.ptr);
                buf_drop(&quoted);
                s = status_failed;
                break;
            }
            size_t k = 0;
            while (k < count && !(str_eq(buf_str(&runs[k].repo), repo) && runs[k].number == n)) {
                k++;
            }
            if (k == count) {
                if (count == cap) {
                    size_t grown = cap == 0 ? 8 : cap * 2;
                    runs = runs == nullptr ? ALLOC(alloc_heap(), struct pr_queued_run, grown)
                                           : ALLOC_RESIZE(alloc_heap(), runs, cap, grown);
                    cap = grown;
                }
                runs[k] = (struct pr_queued_run){.repo = pr_buf_of(repo), .number = n};
                count++;
            }
            *DECL_PUSH(runs[k].waiting, alloc_heap()) = *j;
            *j = (struct forgejo_runner_job){0};
        }
        forgejo_list_drop(&forgejo_runner_job_decl, &jobs);
    }
    forgejo_list_drop(&decl_string, &orgs);
    if (s == status_ok && count == 0) {
        pr_say(w, "no job is waiting for a runner; %lld running\n", (long long)running);
    } else if (s == status_ok) {
        struct buf joined;
        buf_init(&joined, alloc_heap());
        for (size_t i = 0; i < count; i++) {
            struct pr_error e;
            if (pr_queued_read(c, &runs[i], &e) != status_ok) {
                str text = pr_error_text(&e);
                buf_format(&joined, "%s%.*s", joined.len > 0 ? "\n" : "", (int)text.len, text.ptr);
            }
        }
        if (joined.len > 0) {
            pr_fail_text(err, buf_str(&joined));
            s = status_failed;
        } else {
            pr_write_queue(runs, count, running, now, w);
        }
        buf_drop(&joined);
    }
    for (size_t i = 0; i < count; i++) {
        pr_queued_run_drop(&runs[i]);
    }
    if (runs != nullptr) {
        ALLOC_DROP(alloc_heap(), runs, cap);
    }
    return s;
}

enum status pr_ci_queue(struct pr_out w, struct pr_error *err) {
    struct forgejo_client *c = nullptr;
    if (pr_client(&c, err) != status_ok) {
        return status_failed;
    }
    enum status s = pr_ci_queue_on(c, pr_now_ns(), w, err);
    forgejo_client_free(c);
    return s;
}
