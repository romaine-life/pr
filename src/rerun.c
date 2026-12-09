// Rerunning a run's jobs (rerun.go).
#include "internal.h"

bool pr_is_need(str need, str name) {
    str before;
    return str_eq(need, name) ||
           (pr_strip_suffix(need, name, &before) && before.len > 0 && before.ptr[before.len - 1] == '.');
}

void pr_first_failures(const struct forgejo_job_list *jobs, struct pr_jobs *out) {
    for (size_t i = 0; i < jobs->len; i++) {
        const struct forgejo_job *j = &jobs->items[i];
        if (!str_eq(buf_str(&j->status), STR("failure"))) {
            continue;
        }
        bool after = false;
        for (size_t n = 0; n < j->needs.len && !after; n++) {
            for (size_t k = 0; k < jobs->len && !after; k++) {
                const struct forgejo_job *o = &jobs->items[k];
                after = str_eq(buf_str(&o->status), STR("failure")) &&
                        pr_is_need(buf_str(&j->needs.items[n]), buf_str(&o->name));
            }
        }
        if (!after) {
            pr_jobs_push(out, j);
        }
    }
}

static bool pr_has_name(const struct forgejo_strings *l, str name) {
    for (size_t i = 0; i < l->len; i++) {
        if (str_eq(buf_str(&l->items[i]), name)) {
            return true;
        }
    }
    return false;
}

void pr_dependents(const struct forgejo_job_list *jobs, const struct forgejo_job *j, struct forgejo_strings *out) {
    struct forgejo_strings seen = {0};
    *DECL_PUSH(seen, alloc_heap()) = pr_buf_of(buf_str(&j->name));
    bool grew = true;
    while (grew) {
        grew = false;
        for (size_t i = 0; i < jobs->len; i++) {
            const struct forgejo_job *k = &jobs->items[i];
            if (pr_has_name(&seen, buf_str(&k->name))) {
                continue;
            }
            bool needs = false;
            for (size_t n = 0; n < k->needs.len && !needs; n++) {
                for (size_t s = 0; s < seen.len && !needs; s++) {
                    needs = pr_is_need(buf_str(&k->needs.items[n]), buf_str(&seen.items[s]));
                }
            }
            if (needs) {
                *DECL_PUSH(seen, alloc_heap()) = pr_buf_of(buf_str(&k->name));
                grew = true;
                *DECL_PUSH(*out, alloc_heap()) = pr_buf_of(buf_str(&k->name));
            }
        }
    }
    forgejo_list_drop(&decl_string, &seen);
}

str pr_run_link(const struct forgejo_job *j) {
    str page = buf_str(&j->html_url);
    size_t at = str_find(page, STR("/jobs/"));
    return str_slice(page, 0, at);
}

enum status pr_rerun_on(struct forgejo_client *c, const struct pr_log_target *t, str job, struct pr_out w,
                        struct pr_error *err) {
    str repo = buf_str(&t->repo);
    struct pr_runs runs = {0};
    struct forgejo_job_list jobs = {0};
    struct pr_jobs picked = {0};
    enum status s = pr_target_runs(c, t, &runs, err);
    if (s == status_ok) {
        s = pr_list_jobs(c, repo, &runs, &jobs, err);
    }
    if (s == status_ok && (t->job >= 0 || job.len > 0)) {
        // The Rust's LogOptions{job, ..Default::default()}: its step is 0, so the jobs a
        // reusable workflow call ran are not added.
        struct pr_log_options opt = {.job = job};
        s = pr_chosen(&jobs, t, &opt, &picked, err);
    } else if (s == status_ok) {
        pr_first_failures(&jobs, &picked);
        if (picked.len == 0) {
            pr_fail(err, pr_other,
                    "nothing failed there; name a job with --job, or give its URL, to rerun one that didn't");
            s = status_failed;
        }
    }
    for (size_t i = 0; i < picked.len && s == status_ok; i++) {
        const struct forgejo_job *j = picked.items[i];
        struct forgejo_error ferr;
        if (forgejo_rerun_job(c, repo, j->id, &ferr) != status_ok) {
            pr_fail_forgejo(err, &ferr);
            pr_wrap(err, "rerunning %.*s (%.*s): ", (int)j->name.len, j->name.ptr, (int)j->status.len,
                    j->status.ptr);
            s = status_failed;
            break;
        }
        pr_say(w, "reran %.*s", (int)j->name.len, j->name.ptr);
        struct forgejo_strings after = {0};
        pr_dependents(&jobs, j, &after);
        if (after.len > 0) {
            pr_say(w, ", with ");
            for (size_t k = 0; k < after.len; k++) {
                pr_say(w, "%s%.*s", k > 0 ? ", " : "", (int)after.items[k].len, after.items[k].ptr);
            }
            pr_say(w, " after it");
        }
        forgejo_list_drop(&decl_string, &after);
        str link = pr_run_link(j);
        pr_say(w, ": %.*s\n", (int)link.len, link.ptr);
    }
    if (s == status_ok) {
        pr_say(w, "follow it with pull-request logs <that URL> --follow\n");
    }
    pr_jobs_drop(&picked);
    forgejo_list_drop(&forgejo_job_decl, &jobs);
    pr_runs_drop(&runs);
    return s;
}

enum status pr_rerun(const struct pr_log_target *t, str job, struct pr_out w, struct pr_error *err) {
    struct forgejo_client *c = nullptr;
    if (pr_client(&c, err) != status_ok) {
        return status_failed;
    }
    enum status s = pr_rerun_on(c, t, job, w, err);
    forgejo_client_free(c);
    return s;
}
