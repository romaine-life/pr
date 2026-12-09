// Which run is a commit's release run (releaserun.go; AGT-81, AGT-84) and what a run delivered
// (delivered.go; SO-4), with the reads every look at a delivery shares.
//
// A commit's statuses name only the runs a push or a pull request started: a run a
// workflow_dispatch started writes none. And a run Forgejo cancelled before it started, because a
// newer run joined its concurrency group, shows a failed status for each of its jobs, though it is
// no failure of the change. So the runs on a commit are read from Forgejo's runs list as well as
// its statuses, and a cancelled run is never the one that failed, published or delivered.
//
// A suite's job that does the work reports it in its job output `delivered`: "applied" for a tofu
// apply that ran, "published <tag>" for a release, image or site it published, "drafted <tag>" for
// a release draft another run publishes, and "none" from the job that decided a push had nothing
// for it to deliver.
#include "internal.h"

void pr_record_copy(const struct decl_type *t, const void *from, void *to) {
    struct buf json;
    buf_init(&json, alloc_heap());
    decl_json_write(t, from, decl_json_compact, &json);
    struct error e;
    if (decl_json_read(t, buf_str(&json), to, alloc_heap(), &e) != status_ok) {
        str why = error_text(&e);
        fault("pr: a record doesn't read back as written: %.*s", (int)why.len, why.ptr);
    }
    buf_drop(&json);
}

bool pr_not_found(const struct pr_error *e) {
    return pr_error_is_forgejo(e, forgejo_not_found);
}

enum status pr_look_suites(const struct pr_look *l, str repo, struct pr_repo_topics *e, bool *listed,
                           struct pr_error *err) {
    struct forgejo_strings topics = {0};
    struct forgejo_error ferr;
    *listed = false;
    if (forgejo_topics(l->forge, repo, &topics, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        return pr_not_found(err) ? status_ok : status_failed;
    }
    pr_read_topics(topics.items, topics.len, e);
    *listed = e->suites.len > 0;
    forgejo_list_drop(&decl_string, &topics);
    return status_ok;
}

struct pr_look_run {
    const struct pr_look *l;
    str repo;
};

STATUS static enum status pr_look_run_state(void *context, int64_t run, struct buf *state, struct pr_error *err) {
    const struct pr_look_run *r = context;
    struct forgejo_run got = {0};
    struct forgejo_error ferr;
    enum status s = forgejo_run(r->l->forge, r->repo, run, &got, &ferr);
    if (s == status_ok) {
        buf_put(state, buf_str(&got.status));
    } else {
        pr_fail_forgejo(err, &ferr);
    }
    decl_drop(&forgejo_run_decl, &got);
    return s;
}

enum status pr_merge_statuses(const struct pr_look *l, str repo, str sha, struct forgejo_status_list *out,
                              struct pr_error *err) {
    struct forgejo_error ferr;
    if (forgejo_statuses(l->forge, repo, sha, out, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        return status_failed;
    }
    struct pr_look_run r = {l, repo};
    return pr_mark_abandoned(out, pr_look_run_state, &r, err);
}

// --- releaserun.go --------------------------------------------------------------------------------

static bool pr_has_run(const struct forgejo_run_list *runs, int64_t number) {
    for (size_t i = 0; i < runs->len; i++) {
        if (runs->items[i].index == number) {
            return true;
        }
    }
    return false;
}

enum status pr_look_commit_runs(const struct pr_look *l, str repo, str sha, const struct forgejo_status_list *statuses,
                                struct forgejo_run_list *out, struct pr_error *err) {
    struct forgejo_error ferr;
    if (forgejo_commit_runs(l->forge, repo, sha, out, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        return status_failed;
    }
    for (size_t i = 0; i < out->len; i++) {
        if (out->items[i].index == 0) {
            out->items[i].index = pr_page_number(buf_str(&out->items[i].html_url));
        }
    }
    for (size_t i = 0; statuses != nullptr && i < statuses->len; i++) {
        int64_t number = pr_run_number(&statuses->items[i]);
        if (number == 0 || pr_has_run(out, number)) {
            continue;
        }
        struct forgejo_run r = {0};
        if (forgejo_run(l->forge, repo, number, &r, &ferr) != status_ok) {
            pr_fail_forgejo(err, &ferr);
            decl_drop(&forgejo_run_decl, &r);
            return status_failed;
        }
        if (r.id == 0) {
            decl_drop(&forgejo_run_decl, &r);
            continue;
        }
        r.index = number;
        *DECL_PUSH(*out, alloc_heap()) = r;
    }
    // Newest first, a stable sort as the Rust's sort_by_key.
    for (size_t i = 1; i < out->len; i++) {
        for (size_t k = i; k > 0 && out->items[k - 1].index < out->items[k].index; k--) {
            struct forgejo_run t = out->items[k];
            out->items[k] = out->items[k - 1];
            out->items[k - 1] = t;
        }
    }
    return status_ok;
}

enum status pr_run_state(const struct pr_look *l, str repo, int64_t number, const struct forgejo_run_list *runs,
                         struct forgejo_run *out, struct pr_error *err) {
    for (size_t i = 0; i < runs->len; i++) {
        if (runs->items[i].index == number) {
            pr_record_copy(&forgejo_run_decl, &runs->items[i], out);
            return status_ok;
        }
    }
    struct forgejo_error ferr;
    if (forgejo_run(l->forge, repo, number, out, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        return status_failed;
    }
    return status_ok;
}

// --- delivered.go ---------------------------------------------------------------------------------

// A run with its jobs, as Forgejo's jobs list gives them.
struct pr_run_facts {
    str repo;
    const struct forgejo_run *run;
    struct forgejo_job_list jobs;
};

static bool pr_job_over(str status) {
    return str_eq(status, STR("success")) || str_eq(status, STR("failure")) || str_eq(status, STR("cancelled")) ||
           str_eq(status, STR("skipped"));
}

static bool pr_status_is(const struct buf *status, const char *want) {
    return str_eq(buf_str(status), str_from(want));
}

// The run and each of its jobs have finished.
static bool pr_facts_over(const struct pr_run_facts *f) {
    if (!forgejo_run_over(f->run)) {
        return false;
    }
    for (size_t i = 0; i < f->jobs.len; i++) {
        if (!pr_job_over(buf_str(&f->jobs.items[i].status))) {
            return false;
        }
    }
    return true;
}

// The run's jobs that failed or were cancelled, by name, appended.
static void pr_facts_unfinished(const struct pr_run_facts *f, struct forgejo_strings *out) {
    for (size_t i = 0; i < f->jobs.len; i++) {
        const struct forgejo_job *j = &f->jobs.items[i];
        if (pr_status_is(&j->status, "failure") || pr_status_is(&j->status, "cancelled")) {
            *DECL_PUSH(*out, alloc_heap()) = pr_buf_of(buf_str(&j->name));
        }
    }
}

// A job of the run failed or was cancelled, or the run itself did.
static bool pr_facts_broke(const struct pr_run_facts *f) {
    if (pr_status_is(&f->run->status, "failure") || pr_status_is(&f->run->status, "cancelled")) {
        return true;
    }
    struct forgejo_strings unfinished = {0};
    pr_facts_unfinished(f, &unfinished);
    bool broke = unfinished.len > 0;
    forgejo_list_drop(&decl_string, &unfinished);
    return broke;
}

// The run has a job of that name that succeeded, not skipped.
static bool pr_facts_succeeded(const struct pr_run_facts *f, str name) {
    for (size_t i = 0; i < f->jobs.len; i++) {
        if (str_eq(buf_str(&f->jobs.items[i].name), name) && pr_status_is(&f->jobs.items[i].status, "success")) {
            return true;
        }
    }
    return false;
}

// The delivered value a job that succeeded reported, "" for none.
static str pr_job_report(const struct forgejo_job *j) {
    str v = STR("");
    for (size_t k = 0; j->outputs.some && k < j->outputs.value.len; k++) {
        if (str_eq(buf_str(&j->outputs.value.items[k].key), STR("delivered"))) {
            v = pr_trim(buf_str(&j->outputs.value.items[k].value));
        }
    }
    return pr_status_is(&j->status, "success") ? v : STR("");
}

// The delivered values its succeeded jobs reported, in job order (slices of the jobs' outputs):
// how many, the first room of them into out.
static size_t pr_facts_reports(const struct pr_run_facts *f, str *out, size_t room) {
    size_t n = 0;
    for (size_t i = 0; i < f->jobs.len; i++) {
        str v = pr_job_report(&f->jobs.items[i]);
        if (v.len > 0) {
            if (n < room) {
                out[n] = v;
            }
            n++;
        }
    }
    return n;
}

// What the run delivered: its first report other than "none", "" where it reported nothing or only
// none.
static str pr_facts_delivery(const struct pr_run_facts *f) {
    for (size_t i = 0; i < f->jobs.len; i++) {
        str v = pr_job_report(&f->jobs.items[i]);
        if (v.len > 0 && !str_eq(v, STR("none"))) {
            return v;
        }
    }
    return STR("");
}

// The run as the delivered post names what stood in for a failed run, appended.
static void pr_facts_describe(const struct pr_run_facts *f, str workflow, struct buf *out) {
    str v = pr_facts_delivery(f);
    buf_put(out, workflow);
    buf_put(out, STR("'s run "));
    pr_run_page(f->repo, f->run->index, out);
    str sha = pr_short(buf_str(&f->run->commit_sha));
    buf_format(out, " on %.*s, which %.*s", (int)sha.len, sha.ptr, (int)(v.len == 0 ? 6 : v.len),
               v.len == 0 ? "passed" : v.ptr);
}

// Whether r, a run of the same workflow as the merge's failed or cancelled run m, carries what m
// didn't deliver (SO-4).
static bool pr_facts_carry(const struct pr_run_facts *m, const struct pr_run_facts *r, bool same_commit) {
    if (!pr_facts_over(r) || pr_facts_broke(r)) {
        return false;
    }
    if (same_commit || pr_facts_delivery(r).len > 0) {
        return true;
    }
    if (pr_facts_reports(r, nullptr, 0) > 0) {
        return false;
    }
    struct forgejo_strings need = {0};
    pr_facts_unfinished(m, &need);
    // Cancelled before any job was made: no job of r can be matched to it.
    bool all = need.len > 0;
    for (size_t i = 0; i < need.len && all; i++) {
        all = pr_facts_succeeded(r, buf_str(&need.items[i]));
    }
    forgejo_list_drop(&decl_string, &need);
    return all;
}

STATUS static enum status pr_facts_read(const struct pr_look *l, str repo, const struct forgejo_run *run,
                                        struct pr_run_facts *out, struct pr_error *err) {
    *out = (struct pr_run_facts){.repo = repo, .run = run};
    struct forgejo_error ferr;
    if (forgejo_jobs(l->forge, repo, run->id, &out->jobs, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        return status_failed;
    }
    return status_ok;
}

static void pr_facts_drop(struct pr_run_facts *f) {
    forgejo_list_drop(&forgejo_job_decl, &f->jobs);
}

// What one workflow's search for a carrier found.
struct pr_carry_search {
    const struct pr_look *l;
    str repo;
    str branch;
    str sha;
    bool later_read;
    struct forgejo_strings later;
    bool going;
    struct pr_failed_runs replaced_failed;
};

// Looks for the run on a commit after sha that carries workflow's failed run m: *found with its
// description appended to name.
STATUS static enum status pr_carrier(struct pr_carry_search *c, str workflow, const struct pr_run_facts *m, bool *found,
                                     struct buf *name, struct pr_error *err) {
    *found = false;
    struct forgejo_error ferr;
    if (!c->later_read) {
        struct forgejo_commit_list commits = {0};
        if (forgejo_after(c->l->forge, c->repo, c->branch, c->sha, &commits, &ferr) != status_ok) {
            pr_fail_forgejo(err, &ferr);
            forgejo_list_drop(&forgejo_commit_decl, &commits);
            return status_failed;
        }
        pr_holders(&commits, c->sha, &c->later);
        forgejo_list_drop(&forgejo_commit_decl, &commits);
        c->later_read = true;
    }
    for (size_t i = 0; i < c->later.len; i++) {
        struct forgejo_run_list on = {0};
        if (pr_look_commit_runs(c->l, c->repo, buf_str(&c->later.items[i]), nullptr, &on, err) != status_ok) {
            forgejo_list_drop(&forgejo_run_decl, &on);
            return status_failed;
        }
        const struct forgejo_run *run = nullptr;
        for (size_t k = 0; k < on.len && run == nullptr; k++) {
            if (str_eq(buf_str(&on.items[k].workflow), workflow) && !pr_status_is(&on.items[k].status, "cancelled")) {
                run = &on.items[k];
            }
        }
        if (run == nullptr) {
            forgejo_list_drop(&forgejo_run_decl, &on);
            continue;
        }
        struct pr_run_facts r;
        if (pr_facts_read(c->l, c->repo, run, &r, err) != status_ok) {
            pr_facts_drop(&r);
            forgejo_list_drop(&forgejo_run_decl, &on);
            return status_failed;
        }
        bool stop = false;
        if (!pr_facts_over(&r)) {
            c->going = true;
            stop = true;
        } else if (pr_facts_carry(m, &r, false)) {
            pr_facts_describe(&r, workflow, name);
            *found = true;
            stop = true;
        } else if (pr_facts_broke(&r)) {
            pr_failed_runs_push(&c->replaced_failed, c->repo, r.run->index, false);
        }
        pr_facts_drop(&r);
        forgejo_list_drop(&forgejo_run_decl, &on);
        if (stop) {
            break;
        }
    }
    return status_ok;
}

static void pr_failed_runs_copy(const struct pr_failed_runs *from, struct pr_failed_runs *to) {
    for (size_t i = 0; i < from->len; i++) {
        const struct pr_failed_run *f = &from->items[i];
        struct pr_failed_run *t = pr_failed_runs_push(to, STR(""), f->number, f->dead);
        pr_buf_set(&t->url, buf_str(&f->url));
    }
}

STATUS static enum status pr_carriers(const struct pr_look *l, str repo, str branch, str sha,
                                      const struct forgejo_run_list *runs, const struct pr_failed_runs *on_sha,
                                      const struct forgejo_strings *workflows, struct buf *held, bool *going,
                                      struct pr_failed_runs *failed, struct pr_error *err);

enum status pr_carried(const struct pr_look *l, str repo, str branch, str sha,
                       const struct forgejo_status_list *statuses, struct buf *held, bool *going,
                       struct pr_failed_runs *failed, struct pr_error *err) {
    *going = false;
    struct forgejo_run_list runs = {0}; // newest first
    if (pr_look_commit_runs(l, repo, sha, statuses, &runs, err) != status_ok) {
        forgejo_list_drop(&forgejo_run_decl, &runs);
        return status_failed;
    }
    struct pr_failed_runs on_sha = {0};
    pr_failed_runs(repo, statuses, &on_sha);
    struct forgejo_strings workflows = {0};
    for (size_t i = 0; i < runs.len; i++) {
        const struct forgejo_run *run = &runs.items[i];
        const struct pr_failed_run *f = pr_failed_run_of(&on_sha, run->index);
        bool dead = f != nullptr && f->dead;
        bool listed = false;
        for (size_t k = 0; k < workflows.len && !listed; k++) {
            listed = str_eq(buf_str(&workflows.items[k]), buf_str(&run->workflow));
        }
        if ((pr_status_is(&run->status, "failure") || pr_status_is(&run->status, "cancelled") || dead) && !listed) {
            *DECL_PUSH(workflows, alloc_heap()) = pr_buf_of(buf_str(&run->workflow));
        }
    }
    enum status s = status_ok;
    if (workflows.len == 0) {
        // The statuses say a run failed, and no run on sha shows it: nothing to carry.
        pr_failed_runs_copy(&on_sha, failed);
    } else {
        s = pr_carriers(l, repo, branch, sha, &runs, &on_sha, &workflows, held, going, failed, err);
    }
    forgejo_list_drop(&decl_string, &workflows);
    pr_failed_runs_drop(&on_sha);
    forgejo_list_drop(&forgejo_run_decl, &runs);
    return s;
}

STATUS static enum status pr_carriers(const struct pr_look *l, str repo, str branch, str sha,
                                      const struct forgejo_run_list *runs, const struct pr_failed_runs *on_sha,
                                      const struct forgejo_strings *workflows, struct buf *held, bool *going,
                                      struct pr_failed_runs *failed, struct pr_error *err) {
    enum status s = status_ok;
    struct pr_carry_search c = {.l = l, .repo = repo, .branch = branch, .sha = sha};
    struct forgejo_strings names = {0};
    bool waiting = true; // every workflow without a carrier had its run cancelled
    for (size_t w = 0; w < workflows->len && s == status_ok; w++) {
        str workflow = buf_str(&workflows->items[w]);
        const struct forgejo_run *newest = nullptr;
        for (size_t i = 0; i < runs->len && newest == nullptr; i++) {
            if (str_eq(buf_str(&runs->items[i].workflow), workflow)) {
                newest = &runs->items[i];
            }
        }
        if (newest == nullptr) {
            continue; // each workflow came from a run of it
        }
        struct pr_run_facts m;
        s = pr_facts_read(l, repo, newest, &m, err);
        const struct pr_failed_run *f = pr_failed_run_of(on_sha, newest->index);
        bool dead = f != nullptr && f->dead;
        if (s == status_ok && !dead) {
            if (!pr_facts_over(&m)) {
                c.going = true;
                pr_facts_drop(&m);
                continue;
            }
            if (pr_facts_carry(&m, &m, true)) {
                struct buf *name = DECL_PUSH(names, alloc_heap());
                buf_init(name, alloc_heap());
                pr_facts_describe(&m, workflow, name);
                pr_facts_drop(&m);
                continue;
            }
        }
        bool found = false;
        struct buf name;
        buf_init(&name, alloc_heap());
        if (s == status_ok) {
            s = pr_carrier(&c, workflow, &m, &found, &name, err);
        }
        if (s == status_ok) {
            if (!found && (!pr_status_is(&newest->status, "cancelled") || dead)) {
                waiting = false;
            }
            *DECL_PUSH(names, alloc_heap()) = name;
        } else {
            buf_drop(&name);
        }
        pr_facts_drop(&m);
    }
    if (s == status_ok) {
        bool missing = false;
        for (size_t i = 0; i < names.len; i++) {
            missing = missing || names.items[i].len == 0;
        }
        if (missing || (c.going && names.len < workflows->len)) {
            if (!waiting) {
                *going = c.going;
                pr_failed_runs_copy(on_sha, failed);
            } else if (c.replaced_failed.len > 0 && !c.going) {
                // What replaced a cancelled run failed: that failure is the session's to hear.
                pr_failed_runs_copy(&c.replaced_failed, failed);
            } else {
                *going = c.going;
            }
        } else {
            for (size_t i = 0; i < names.len; i++) {
                if (i > 0) {
                    buf_put(held, STR(" and "));
                }
                buf_put(held, buf_str(&names.items[i]));
            }
        }
    }
    forgejo_list_drop(&decl_string, &names);
    forgejo_list_drop(&decl_string, &c.later);
    pr_failed_runs_drop(&c.replaced_failed);
    return s;
}

enum status pr_main_delivered(const struct pr_look *l, str repo, str sha, struct buf *delivered, struct buf *page,
                              struct pr_error *err) {
    struct forgejo_run_list runs = {0};
    if (pr_look_commit_runs(l, repo, sha, nullptr, &runs, err) != status_ok) {
        forgejo_list_drop(&forgejo_run_decl, &runs);
        return status_failed;
    }
    struct forgejo_strings seen = {0};
    str said = STR("");
    int64_t said_run = 0;
    enum status s = status_ok;
    for (size_t i = 0; i < runs.len && s == status_ok; i++) {
        const struct forgejo_run *run = &runs.items[i];
        bool again = false;
        for (size_t k = 0; k < seen.len && !again; k++) {
            again = str_eq(buf_str(&seen.items[k]), buf_str(&run->workflow));
        }
        if (again) {
            continue;
        }
        *DECL_PUSH(seen, alloc_heap()) = pr_buf_of(buf_str(&run->workflow));
        struct pr_run_facts f;
        s = pr_facts_read(l, repo, run, &f, err);
        size_t count = s == status_ok ? pr_facts_reports(&f, nullptr, 0) : 0;
        str *reports = ALLOC_ZEROED(alloc_heap(), str, count + 1);
        pr_facts_reports(&f, reports, count);
        bool applied = false;
        for (size_t k = 0; k < count && !applied; k++) {
            if (str_eq(reports[k], STR("applied"))) {
                applied = true;
            } else if (str_eq(reports[k], STR("none")) && said.len == 0) {
                said = STR("none");
                said_run = run->index;
            } else if (!str_eq(reports[k], STR("none"))) {
                // A release or image it published or drafted is the release's to name.
                said = STR("-");
                said_run = 0;
            }
        }
        ALLOC_DROP(alloc_heap(), reports, count + 1);
        pr_facts_drop(&f);
        if (applied) {
            buf_put(delivered, STR("applied"));
            pr_run_page(repo, run->index, page);
            forgejo_list_drop(&decl_string, &seen);
            forgejo_list_drop(&forgejo_run_decl, &runs);
            return status_ok;
        }
    }
    if (s == status_ok && str_eq(said, STR("none"))) {
        buf_put(delivered, said);
        pr_run_page(repo, said_run, page);
    }
    forgejo_list_drop(&decl_string, &seen);
    forgejo_list_drop(&forgejo_run_decl, &runs);
    return s;
}
