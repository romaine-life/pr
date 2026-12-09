// Why a home Forgejo job waits (runners.go; AGT-71). Forgejo hands a waiting job to a runner that
// has every label its runs-on names, so a job waits while each such runner is offline or busy, or
// forever when no runner has them all. The runners and their labels are the API's; which runner a
// running job is on is not, so it is read from the first line of the job's log, where the runner
// names itself by its UUID.
#include "internal.h"

// A job a runner is running, and the runner's UUID ("" when its log didn't say).
struct pr_busy {
    struct forgejo_runner_job job;
    struct buf runner;
};

// The runners and the jobs waiting and running across the token's organizations.
struct pr_ci_state {
    struct forgejo_runner_list runners;
    struct forgejo_runner_job_list waiting;
    struct pr_busy *running;
    size_t running_len;
    size_t running_cap;
};

static void pr_ci_state_drop(struct pr_ci_state *s) {
    forgejo_list_drop(&forgejo_runner_decl, &s->runners);
    forgejo_list_drop(&forgejo_runner_job_decl, &s->waiting);
    for (size_t i = 0; i < s->running_len; i++) {
        decl_drop(&forgejo_runner_job_decl, &s->running[i].job);
        buf_drop(&s->running[i].runner);
    }
    if (s->running != nullptr) {
        ALLOC_DROP(alloc_heap(), s->running, s->running_cap);
    }
    *s = (struct pr_ci_state){0};
}

// The repo of a job's web page, as html_url gives it: Go's ^https://[^/]+/([^/]+/[^/]+)/actions/runs/.
static bool pr_job_page_repo(str page, str *repo) {
    str rest;
    if (!pr_strip_prefix(page, STR("https://"), &rest)) {
        return false;
    }
    str host;
    str path;
    if (!pr_cut(rest, STR("/"), &host, &path) || host.len == 0) {
        return false;
    }
    str owner;
    str after;
    str name;
    str tail;
    if (!pr_cut(path, STR("/"), &owner, &after) || owner.len == 0 || !pr_cut(after, STR("/"), &name, &tail) ||
        name.len == 0 || !pr_strip_prefix(tail, STR("actions/runs/"), &tail)) {
        return false;
    }
    *repo = str_slice(path, 0, owner.len + 1 + name.len);
    return true;
}

// The UUID of the runner running j, from its log, appended; nothing when the log can't say.
static void pr_runner_of(struct forgejo_client *c, const struct forgejo_runner_job *j, struct buf *out) {
    str repo;
    if (!pr_job_page_repo(buf_str(&j->html_url), &repo)) {
        return;
    }
    struct buf head;
    buf_init(&head, alloc_heap());
    struct forgejo_error ferr;
    str uuid;
    if (forgejo_log_head(c, repo, j->id, 1024, &head, &ferr) == status_ok &&
        pr_match(pr_pattern_runner_line, buf_str(&head), 0, nullptr, nullptr, &uuid)) {
        buf_put(out, uuid);
    }
    buf_drop(&head);
}

STATUS static enum status pr_read_ci(struct forgejo_client *c, struct pr_ci_state *s, struct pr_error *err) {
    struct forgejo_strings orgs = {0};
    struct forgejo_error ferr;
    if (forgejo_orgs(c, &orgs, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        forgejo_list_drop(&decl_string, &orgs);
        return status_failed;
    }
    enum status st = status_ok;
    for (size_t o = 0; o < orgs.len && st == status_ok; o++) {
        str org = buf_str(&orgs.items[o]);
        struct forgejo_runner_list runners = {0};
        if (forgejo_org_runners(c, org, &runners, &ferr) != status_ok) {
            pr_fail_forgejo(err, &ferr);
            pr_wrap(err, "%.*s's runners: ", (int)org.len, org.ptr);
            forgejo_list_drop(&forgejo_runner_decl, &runners);
            st = status_failed;
            break;
        }
        for (size_t i = 0; i < runners.len; i++) {
            bool held = false;
            for (size_t k = 0; k < s->runners.len && !held; k++) {
                held = s->runners.items[k].id == runners.items[i].id;
            }
            if (!held) {
                *DECL_PUSH(s->runners, alloc_heap()) = runners.items[i];
                runners.items[i] = (struct forgejo_runner){0};
            }
        }
        forgejo_list_drop(&forgejo_runner_decl, &runners);
        struct forgejo_runner_job_list jobs = {0};
        if (forgejo_runner_jobs(c, org, &jobs, &ferr) != status_ok) {
            pr_fail_forgejo(err, &ferr);
            pr_wrap(err, "%.*s's jobs: ", (int)org.len, org.ptr);
            forgejo_list_drop(&forgejo_runner_job_decl, &jobs);
            st = status_failed;
            break;
        }
        for (size_t i = 0; i < jobs.len; i++) {
            str status = buf_str(&jobs.items[i].status);
            if (str_eq(status, STR("waiting"))) {
                *DECL_PUSH(s->waiting, alloc_heap()) = jobs.items[i];
                jobs.items[i] = (struct forgejo_runner_job){0};
            } else if (str_eq(status, STR("running"))) {
                if (s->running_len == s->running_cap) {
                    size_t cap = s->running_cap == 0 ? 8 : s->running_cap * 2;
                    s->running = s->running == nullptr
                                     ? ALLOC(alloc_heap(), struct pr_busy, cap)
                                     : ALLOC_RESIZE(alloc_heap(), s->running, s->running_cap, cap);
                    s->running_cap = cap;
                }
                struct pr_busy *b = &s->running[s->running_len++];
                buf_init(&b->runner, alloc_heap());
                pr_runner_of(c, &jobs.items[i], &b->runner);
                b->job = jobs.items[i];
                jobs.items[i] = (struct forgejo_runner_job){0};
            }
        }
        forgejo_list_drop(&forgejo_runner_job_decl, &jobs);
    }
    forgejo_list_drop(&decl_string, &orgs);
    return st;
}

// Whether runner r has every label runs-on names (records.Takes).
static bool pr_can_take(const struct forgejo_runner *r, const struct buf *runs_on, size_t count) {
    return sproto_takes(r->labels.items, r->labels.len, runs_on, count);
}

// The list's items joined with sep, to w.
static void pr_say_joined(struct pr_out w, const struct buf *l, size_t count, const char *sep) {
    for (size_t i = 0; i < count; i++) {
        pr_say(w, "%s%.*s", i > 0 ? sep : "", (int)l[i].len, l[i].ptr);
    }
}

// One runner, its labels and the jobs it is running.
static void pr_write_runner(const struct pr_ci_state *s, const struct forgejo_runner *r, struct pr_out w) {
    pr_say(w, "  %.*s: %.*s, labels ", (int)r->name.len, r->name.ptr, (int)r->status.len, r->status.ptr);
    pr_say_joined(w, r->labels.items, r->labels.len, ", ");
    pr_say(w, "\n");
    for (size_t i = 0; i < s->running_len; i++) {
        const struct pr_busy *b = &s->running[i];
        if (str_eq(buf_str(&b->runner), buf_str(&r->uuid))) {
            pr_say(w, "    running %.*s: %.*s\n", (int)b->job.name.len, b->job.name.ptr, (int)b->job.html_url.len,
                   b->job.html_url.ptr);
        }
    }
}

// What job j needs, which runners have it and what each is doing.
static void pr_write_waiting(const struct pr_ci_state *s, const struct forgejo_job *j, struct pr_out w) {
    const struct buf *runs_on = j->runs_on.items;
    size_t runs_on_len = j->runs_on.len;
    pr_say(w, "== %.*s (waiting)\n%.*s\n", (int)j->name.len, j->name.ptr, (int)j->html_url.len, j->html_url.ptr);
    if (runs_on_len == 0) {
        pr_say(w, "its runs-on names no runner labels, and Forgejo gives such a job to no runner\n\n");
        return;
    }
    pr_say(w, "needs a runner with: ");
    pr_say_joined(w, runs_on, runs_on_len, ", ");
    pr_say(w, "\n");
    size_t able = 0;
    for (size_t i = 0; i < s->runners.len; i++) {
        able += pr_can_take(&s->runners.items[i], runs_on, runs_on_len) ? 1 : 0;
    }
    if (able == 0) {
        pr_say(w, "no runner has all of those labels, so it waits until one does:\n");
        for (size_t i = 0; i < s->runners.len; i++) {
            const struct forgejo_runner *r = &s->runners.items[i];
            pr_say(w, "  %.*s (%.*s) has ", (int)r->name.len, r->name.ptr, (int)r->status.len, r->status.ptr);
            pr_say_joined(w, r->labels.items, r->labels.len, ", ");
            pr_say(w, "; lacks ");
            bool first = true;
            for (size_t l = 0; l < runs_on_len; l++) {
                bool has = false;
                for (size_t k = 0; k < r->labels.len && !has; k++) {
                    has = str_eq(buf_str(&r->labels.items[k]), buf_str(&runs_on[l]));
                }
                if (!has) {
                    pr_say(w, "%s%.*s", first ? "" : ", ", (int)runs_on[l].len, runs_on[l].ptr);
                    first = false;
                }
            }
            pr_say(w, "\n");
        }
        pr_say(w, "\n");
        return;
    }
    size_t online = 0;
    str idle = {0};
    for (size_t i = 0; i < s->runners.len; i++) {
        const struct forgejo_runner *r = &s->runners.items[i];
        if (!pr_can_take(r, runs_on, runs_on_len)) {
            continue;
        }
        pr_write_runner(s, r, w);
        if (!str_eq(buf_str(&r->status), STR("offline"))) {
            online++;
        }
        if (str_eq(buf_str(&r->status), STR("idle")) && idle.len == 0) {
            idle = buf_str(&r->name);
        }
    }
    if (online == 0) {
        pr_say(w, "every runner that can take it is offline\n");
    } else if (idle.len > 0) {
        pr_say(w, "%.*s is idle and has those labels, so no runner is what it waits on\n", (int)idle.len, idle.ptr);
    }
    size_t ahead = 0;
    for (size_t i = 0; i < s->waiting.len; i++) {
        const struct forgejo_runner_job *o = &s->waiting.items[i];
        if (o->id == j->id) {
            continue;
        }
        bool takes = false;
        for (size_t k = 0; k < s->runners.len && !takes; k++) {
            takes = pr_can_take(&s->runners.items[k], runs_on, runs_on_len) && pr_can_take(&s->runners.items[k], o->runs_on.items, o->runs_on.len);
        }
        ahead += takes ? 1 : 0;
    }
    if (ahead > 0) {
        pr_say(w,
               "%zu other waiting jobs need the same runners; Forgejo hands out higher-priority runs first, then the "
               "longest waiting\n",
               ahead);
    }
    pr_say(w, "\n");
}

// Lists every runner, what it runs and how many waiting jobs it could take, then the waiting jobs
// no runner can take.
static void pr_write_all_runners(const struct pr_ci_state *s, struct pr_out w) {
    for (size_t i = 0; i < s->runners.len; i++) {
        const struct forgejo_runner *r = &s->runners.items[i];
        pr_write_runner(s, r, w);
        size_t n = 0;
        for (size_t k = 0; k < s->waiting.len; k++) {
            n += pr_can_take(r, s->waiting.items[k].runs_on.items, s->waiting.items[k].runs_on.len) ? 1 : 0;
        }
        if (n > 0) {
            pr_say(w, "    could take %zu waiting jobs\n", n);
        }
    }
    size_t unknown = 0;
    for (size_t i = 0; i < s->running_len; i++) {
        unknown += s->running[i].runner.len == 0 ? 1 : 0;
    }
    if (unknown > 0) {
        pr_say(w, "%zu running jobs didn't say which runner has them\n", unknown);
    }
    for (size_t i = 0; i < s->waiting.len; i++) {
        const struct forgejo_runner_job *j = &s->waiting.items[i];
        bool takes = false;
        for (size_t k = 0; k < s->runners.len && !takes; k++) {
            takes = pr_can_take(&s->runners.items[k], j->runs_on.items, j->runs_on.len);
        }
        if (takes) {
            continue;
        }
        pr_say(w, "no runner can take %.*s, which ", (int)j->name.len, j->name.ptr);
        if (j->runs_on.len == 0) {
            pr_say(w, "names no runner labels");
        } else {
            pr_say(w, "needs ");
            pr_say_joined(w, j->runs_on.items, j->runs_on.len, ", ");
        }
        pr_say(w, ": %.*s\n", (int)j->html_url.len, j->html_url.ptr);
    }
    if (s->waiting.len > 0) {
        pr_say(w,
               "%zu jobs are waiting; pull-request queue says whose, by repo and run, and how long each has waited\n",
               s->waiting.len);
    }
}

enum status pr_runners_on(struct forgejo_client *c, const struct pr_log_target *t, str job, struct pr_out w,
                          struct pr_error *err) {
    struct pr_ci_state s = {0};
    if (pr_read_ci(c, &s, err) != status_ok) {
        pr_ci_state_drop(&s);
        return status_failed;
    }
    if (t == nullptr) {
        pr_write_all_runners(&s, w);
        pr_ci_state_drop(&s);
        return status_ok;
    }
    str repo = buf_str(&t->repo);
    struct pr_runs runs = {0};
    struct forgejo_job_list all = {0};
    struct pr_jobs jobs = {0};
    enum status st = pr_target_runs(c, t, &runs, err);
    if (st == status_ok) {
        st = pr_list_jobs(c, repo, &runs, &all, err);
    }
    if (st == status_ok && (t->job >= 0 || job.len > 0)) {
        struct pr_log_options opt = {.job = job};
        st = pr_named(&all, t, &opt, &jobs, err);
    } else if (st == status_ok) {
        for (size_t i = 0; i < all.len; i++) {
            pr_jobs_push(&jobs, &all.items[i]);
        }
    }
    if (st == status_ok) {
        // The target repo's own runners are the ones that can take its jobs, a repo's or a user's
        // runner included, which the organizations' lists don't carry.
        forgejo_list_drop(&forgejo_runner_decl, &s.runners);
        struct forgejo_error ferr;
        if (forgejo_runners(c, repo, &s.runners, &ferr) != status_ok) {
            pr_fail_forgejo(err, &ferr);
            pr_wrap(err, "%.*s's runners: ", (int)repo.len, repo.ptr);
            st = status_failed;
        }
    }
    if (st == status_ok) {
        // A blocked job waits on the jobs it needs, not on a runner: one named is told whole, the
        // rest of a run are one line.
        bool wrote = false;
        struct forgejo_strings blocked = {0};
        for (size_t i = 0; i < jobs.len; i++) {
            const struct forgejo_job *j = jobs.items[i];
            str status = buf_str(&j->status);
            if (str_eq(status, STR("waiting"))) {
                pr_write_waiting(&s, j, w);
                wrote = true;
            } else if (str_eq(status, STR("blocked")) && jobs.len == 1) {
                pr_say(w, "== %.*s (blocked)\n%.*s\nwaits for the jobs it needs to finish, not a runner: ",
                       (int)j->name.len, j->name.ptr, (int)j->html_url.len, j->html_url.ptr);
                pr_say_joined(w, j->needs.items, j->needs.len, ", ");
                pr_say(w, "\n");
                wrote = true;
            } else if (str_eq(status, STR("blocked"))) {
                *DECL_PUSH(blocked, alloc_heap()) = pr_buf_of(buf_str(&j->name));
            }
        }
        if (blocked.len > 0) {
            pr_say(w, "%zu more wait for the jobs they need, not a runner: ", blocked.len);
            pr_say_joined(w, blocked.items, blocked.len, "; ");
            pr_say(w, "\n");
            wrote = true;
        }
        if (!wrote) {
            pr_say(w, "nothing there is waiting: ");
            for (size_t i = 0; i < jobs.len; i++) {
                const struct forgejo_job *j = jobs.items[i];
                pr_say(w, "%s%.*s %.*s", i > 0 ? ", " : "", (int)j->name.len, j->name.ptr, (int)j->status.len,
                       j->status.ptr);
            }
            pr_say(w, "\n");
        }
        forgejo_list_drop(&decl_string, &blocked);
    }
    pr_jobs_drop(&jobs);
    forgejo_list_drop(&forgejo_job_decl, &all);
    pr_runs_drop(&runs);
    pr_ci_state_drop(&s);
    return st;
}

enum status pr_runners(const struct pr_log_target *t, str job, struct pr_out w, struct pr_error *err) {
    struct forgejo_client *c = nullptr;
    if (pr_client(&c, err) != status_ok) {
        return status_failed;
    }
    enum status s = pr_runners_on(c, t, job, w, err);
    forgejo_client_free(c);
    return s;
}
