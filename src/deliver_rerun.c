// Running a release again on the session's word that it failed outside the change (deliver.go,
// AGT-23, AHT-154).
#include "internal.h"

#include "base/dates.h"

// Records a rerun on t: when, and why, from now.
static void pr_reran(const struct pr_look *l, struct sproto_target *t, const struct forgejo_strings *ran, str why) {
    if (ran->len == 0) {
        return;
    }
    int64_t now = l->now(l->context);
    t->reran = now;
    pr_buf_set(&t->rerun_why, why);
    t->since = now;
}

// Starts t afresh as only its repo, and, where started is set, the run strip-owner started.
static void pr_target_afresh(struct sproto_target *t, str repo, int64_t started, str run) {
    decl_drop(&sproto_target_decl, t);
    pr_record_copy(&sproto_target_decl, &(struct sproto_target){0}, t);
    pr_buf_set(&t->repo, repo);
    t->started = started;
    pr_buf_set(&t->run, run);
}

// Runs every failed run the statuses name again, all its jobs on the same commit. One a killed
// runner left with jobs blocked for good hasn't finished, and Forgejo reruns only a finished run, so
// it is cancelled first. ran gets the runs it started again, those before a failure included.
STATUS static enum status pr_rerun_failed(const struct pr_look *l, str repo, const struct forgejo_status_list *statuses,
                                          struct forgejo_strings *ran, struct pr_error *err) {
    struct pr_failed_runs failed = {0};
    pr_failed_runs(repo, statuses, &failed);
    enum status s = status_ok;
    for (size_t i = 0; i < failed.len && s == status_ok; i++) {
        const struct pr_failed_run *r = &failed.items[i];
        struct forgejo_run run = {0};
        struct forgejo_error ferr;
        s = forgejo_run(l->forge, repo, r->number, &run, &ferr);
        str status = buf_str(&run.status);
        bool skip = false;
        if (s == status_ok && !str_eq(status, STR("failure")) && !str_eq(status, STR("cancelled"))) {
            skip = !r->dead;
            if (!skip) {
                s = forgejo_cancel(l->forge, repo, run.id, &ferr);
            }
        }
        if (s == status_ok && !skip) {
            s = forgejo_rerun(l->forge, repo, run.id, &ferr);
        }
        if (s != status_ok) {
            pr_fail_forgejo(err, &ferr);
            pr_wrap(err, "rerunning %.*s: ", (int)r->url.len, r->url.ptr);
        } else if (!skip) {
            *DECL_PUSH(*ran, alloc_heap()) = pr_buf_of(buf_str(&r->url));
        }
        decl_drop(&forgejo_run_decl, &run);
    }
    pr_failed_runs_drop(&failed);
    return s;
}

// Starts each failed run's workflow afresh on branch, once per workflow; ran gets what it started.
STATUS static enum status pr_start_failed_on(const struct pr_look *l, str repo, str branch,
                                             const struct pr_failed_runs *failed, struct forgejo_strings *ran,
                                             struct pr_error *err) {
    struct forgejo_strings started = {0};
    enum status s = status_ok;
    for (size_t i = 0; i < failed->len && s == status_ok; i++) {
        const struct pr_failed_run *r = &failed->items[i];
        struct forgejo_run run = {0};
        struct forgejo_error ferr;
        if (forgejo_run(l->forge, repo, r->number, &run, &ferr) != status_ok) {
            pr_fail_forgejo(err, &ferr);
            s = status_failed;
        } else if (run.workflow.len == 0) {
            pr_fail(err, pr_other, "%.*s names no workflow to start again", (int)r->url.len, r->url.ptr);
            s = status_failed;
        }
        str workflow = buf_str(&run.workflow);
        bool again = false;
        for (size_t k = 0; s == status_ok && k < started.len && !again; k++) {
            again = str_eq(buf_str(&started.items[k]), workflow);
        }
        if (s == status_ok && !again) {
            if (forgejo_dispatch(l->forge, repo, workflow, branch, &ferr) != status_ok) {
                pr_fail_forgejo(err, &ferr);
                pr_wrap(err, "starting %.*s on %.*s: ", (int)workflow.len, workflow.ptr, (int)branch.len,
                        branch.ptr);
                s = status_failed;
            } else {
                *DECL_PUSH(started, alloc_heap()) = pr_buf_of(workflow);
                struct buf *x = DECL_PUSH(*ran, alloc_heap());
                buf_init(x, alloc_heap());
                buf_format(x, "%.*s on %.*s", (int)workflow.len, workflow.ptr, (int)branch.len, branch.ptr);
            }
        }
        decl_drop(&forgejo_run_decl, &run);
    }
    forgejo_list_drop(&decl_string, &started);
    return s;
}

// Starts the repo's release workflow on branch for a merged PR whose runs all passed and released
// nothing of it (PIPT-37). The run is followed as one strip-owner started.
STATUS static enum status pr_start_unreleased(const struct pr_look *l, const struct sproto_note *n,
                                              struct sproto_delivery *d, str branch,
                                              const struct forgejo_status_list *statuses, str why,
                                              struct forgejo_strings *ran, struct pr_error *err) {
    int64_t pending = 0;
    int64_t failing = 0;
    int64_t neutral = 0;
    pr_tally(statuses, &pending, &failing, &neutral);
    str repo = buf_str(&n->repo);
    if (statuses->len == 0 || pending > 0) {
        str merge = pr_short(buf_str(&n->merge));
        pr_fail(err, pr_other, "no failed run on its merge commit %.*s to rerun", (int)merge.len, merge.ptr);
        return status_failed;
    }
    struct buf workflow;
    buf_init(&workflow, alloc_heap());
    bool pushes = false;
    enum status s = pr_push_workflow(l, repo, branch, &workflow, &pushes, err);
    if (s == status_ok && workflow.len == 0) {
        str base = pr_path_base(repo);
        pr_fail(err, pr_other, "%.*s has no release workflow to start", (int)base.len, base.ptr);
        s = status_failed;
    }
    struct forgejo_error ferr;
    if (s == status_ok && forgejo_dispatch(l->forge, repo, buf_str(&workflow), branch, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        pr_wrap(err, "starting %.*s on %.*s: ", (int)workflow.len, workflow.ptr, (int)branch.len, branch.ptr);
        s = status_failed;
    }
    if (s == status_ok) {
        struct buf *x = DECL_PUSH(*ran, alloc_heap());
        buf_init(x, alloc_heap());
        buf_format(x, "%.*s on %.*s", (int)workflow.len, workflow.ptr, (int)branch.len, branch.ptr);
        pr_target_afresh(&d->targets.items[0], repo, l->now(l->context), buf_str(&workflow));
        d->done = false;
        pr_reran(l, &d->targets.items[0], ran, why);
    }
    buf_drop(&workflow);
    return s;
}

// Why a rerun of n's release is refused, "" where it isn't; appended.
static void pr_rerun_refused(const struct sproto_note *n, const struct sproto_target *t, str why, struct buf *out) {
    if (!str_eq(buf_str(&n->host), STR(FORGEJO_HOST))) {
        buf_put(out, STR("strip-owner reruns only a Forgejo PR's release"));
    } else if (pr_trim(why).len == 0) {
        buf_put(out, STR("say why it failed outside the change"));
    } else if (n->merge.len == 0) {
        buf_put(out, STR("it has no merge commit: nothing to rerun"));
    } else if (t->released && t->tag.len > 0) {
        str base = pr_path_base(buf_str(&n->repo));
        buf_format(out, "%.*s's release %.*s already holds the change", (int)base.len, base.ptr, (int)t->tag.len,
                   t->tag.ptr);
    } else if (t->reran > 0 && n->released < t->reran) {
        buf_put(out, STR("strip-owner already reran it, and the rerun hasn't finished"));
    }
}

// Reruns the failed runs on the merge commit, or starts their workflows on branch where it has moved
// past it; d's first target is then followed afresh.
STATUS static enum status pr_rerun_runs(const struct pr_look *l, const struct sproto_note *n,
                                        struct sproto_delivery *d, str branch,
                                        const struct forgejo_status_list *statuses,
                                        const struct pr_failed_runs *failed, str why, struct forgejo_strings *ran,
                                        struct pr_error *err) {
    str repo = buf_str(&n->repo);
    str merge = buf_str(&n->merge);
    // Whether the branch has moved past the merge commit decides how.
    struct forgejo_commit_list after = {0};
    struct forgejo_error ferr;
    if (forgejo_after(l->forge, repo, branch, merge, &after, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        forgejo_list_drop(&forgejo_commit_decl, &after);
        return status_failed;
    }
    struct forgejo_strings holders = {0};
    pr_holders(&after, merge, &holders);
    enum status s = holders.len == 0 ? pr_rerun_failed(l, repo, statuses, ran, err)
                                     : pr_start_failed_on(l, repo, branch, failed, ran, err);
    forgejo_list_drop(&decl_string, &holders);
    forgejo_list_drop(&forgejo_commit_decl, &after);
    if (ran->len > 0) {
        pr_target_afresh(&d->targets.items[0], repo, 0, STR(""));
        d->done = false;
    }
    pr_reran(l, &d->targets.items[0], ran, why);
    if (s == status_ok && ran->len == 0) {
        str sha = pr_short(merge);
        pr_fail(err, pr_other, "the failed runs on its merge commit %.*s haven't finished: nothing to rerun yet",
                (int)sha.len, sha.ptr);
        s = status_failed;
    }
    return s;
}

enum status pr_deliver_rerun(const struct pr_look *l, const struct sproto_note *n, struct sproto_delivery *d, str why,
                             struct forgejo_strings *ran, struct pr_error *err) {
    if (d->targets.len == 0) {
        struct sproto_target *t = DECL_PUSH(d->targets, alloc_heap());
        pr_record_copy(&sproto_target_decl, &(struct sproto_target){0}, t);
        pr_buf_set(&t->repo, buf_str(&n->repo));
        t->since = n->merged > 1 ? n->merged : 1;
    }
    struct buf refused;
    buf_init(&refused, alloc_heap());
    pr_rerun_refused(n, &d->targets.items[0], why, &refused);
    if (refused.len > 0) {
        pr_fail(err, pr_other, "%.*s", (int)refused.len, refused.ptr);
        buf_drop(&refused);
        return status_failed;
    }
    buf_drop(&refused);
    str repo = buf_str(&n->repo);
    struct buf branch;
    buf_init(&branch, alloc_heap());
    struct forgejo_status_list statuses = {0};
    struct forgejo_error ferr;
    enum status s = forgejo_default_branch(l->forge, repo, &branch, &ferr);
    if (s != status_ok) {
        pr_fail_forgejo(err, &ferr);
    } else {
        s = pr_merge_statuses(l, repo, buf_str(&n->merge), &statuses, err);
    }
    struct pr_failed_runs failed = {0};
    if (s == status_ok) {
        pr_failed_runs(repo, &statuses, &failed);
        s = failed.len == 0 ? pr_start_unreleased(l, n, d, buf_str(&branch), &statuses, why, ran, err)
                            : pr_rerun_runs(l, n, d, buf_str(&branch), &statuses, &failed, why, ran, err);
    }
    pr_failed_runs_drop(&failed);
    forgejo_list_drop(&forgejo_status_decl, &statuses);
    buf_drop(&branch);
    return s;
}

enum status pr_merged_note(const struct pr_look *l, const struct sproto_note *n, struct sproto_note *out, bool *merged,
                           struct pr_error *err) {
    *merged = false;
    struct forgejo_pr p = {0};
    struct forgejo_error ferr;
    if (forgejo_pr(l->forge, buf_str(&n->repo), n->number, &p, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        decl_drop(&forgejo_pr_decl, &p);
        pr_record_copy(&sproto_note_decl, n, out);
        return status_failed;
    }
    pr_record_copy(&sproto_note_decl, n, out);
    if (p.merged && p.merge_commit_sha.len > 0) {
        *merged = true;
        pr_buf_set(&out->state, STR("merged"));
        pr_buf_set(&out->merge, buf_str(&p.merge_commit_sha));
        pr_buf_set(&out->url, buf_str(&p.html_url));
        pr_buf_set(&out->title, buf_str(&p.title));
        struct date_moment at;
        if (date_rfc3339_parse(buf_str(&p.merged_at), &at)) {
            out->merged = at.unix;
        }
    }
    decl_drop(&forgejo_pr_decl, &p);
    return status_ok;
}

enum status pr_rerun_open(const struct pr_look *l, const struct sproto_note *n, str why, struct forgejo_strings *ran,
                          struct pr_error *err) {
    if (!str_eq(buf_str(&n->host), STR(FORGEJO_HOST))) {
        pr_fail(err, pr_other, "strip-owner reruns only a Forgejo PR's runs");
        return status_failed;
    }
    if (pr_trim(why).len == 0) {
        pr_fail(err, pr_other, "say why it failed outside the change");
        return status_failed;
    }
    struct forgejo_pr p = {0};
    struct forgejo_error ferr;
    enum status s = forgejo_pr(l->forge, buf_str(&n->repo), n->number, &p, &ferr);
    if (s != status_ok) {
        pr_fail_forgejo(err, &ferr);
    } else if (p.merged) {
        pr_fail(err, pr_other,
                "it is merged, and strip-owner reruns the release only of a merged PR handed over to it");
        s = status_failed;
    } else if (!str_eq(buf_str(&p.state), STR("open"))) {
        pr_fail(err, pr_other, "it is closed: nothing to rerun");
        s = status_failed;
    }
    struct forgejo_status_list statuses = {0};
    if (s == status_ok) {
        s = pr_merge_statuses(l, buf_str(&n->repo), buf_str(&p.head.sha), &statuses, err);
    }
    if (s == status_ok) {
        s = pr_rerun_failed(l, buf_str(&n->repo), &statuses, ran, err);
    }
    if (s == status_ok && ran->len == 0) {
        str head = pr_short(buf_str(&p.head.sha));
        pr_fail(err, pr_other, "no failed run on its head %.*s to rerun", (int)head.len, head.ptr);
        s = status_failed;
    }
    forgejo_list_drop(&forgejo_status_decl, &statuses);
    decl_drop(&forgejo_pr_decl, &p);
    return s;
}
