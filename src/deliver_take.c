// A change taken up downstream (deliver.go): the repos whose go.mod requires the module a release
// makes, each taking it up by anvil's bump on the suites (MQ-8) or its own dispatch.yml off them
// (PIPT-3), and the runs strip-owner starts for them.
#include "internal.h"

// How old a take-up PR is before an unmergeable one is a conflict: Forgejo calls a PR unmergeable
// while it checks a newly pushed head.
#define PR_CONFLICT_SETTLE 60
// What anvil says on the PR it landed when the change bumps no Go user of its library (MQ-14).
#define PR_NO_BUMP_SAID "writes no dependency bump for this change."

// A file of repo at ref into out; *found false (and no failure) where Forgejo hasn't it.
STATUS static enum status pr_file_found(const struct pr_look *l, str repo, str ref, str path, struct buf *out,
                                        bool *found, struct pr_error *err) {
    struct forgejo_error ferr;
    *found = false;
    if (forgejo_file(l->forge, repo, ref, path, out, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        return pr_not_found(err) ? status_ok : status_failed;
    }
    *found = true;
    return status_ok;
}

// mod_path's go.mod, appended.
static void pr_go_mod_of(str mod_path, struct buf *out) {
    pr_path_join(mod_path, STR("go.mod"), out);
}

enum status pr_holding(const struct pr_look *l, str repo, str sha, int64_t merged,
                       const struct forgejo_release_list *releases, const struct forgejo_release **found,
                       struct pr_error *err) {
    *found = nullptr;
    for (size_t i = releases->len; i > 0; i--) {
        const struct forgejo_release *r = &releases->items[i - 1];
        if (sha.len == 0 || forgejo_unix(buf_str(&r->created)) < merged - 60) {
            continue;
        }
        bool holds = str_eq(buf_str(&r->commit), sha);
        struct forgejo_error ferr;
        if (!holds && forgejo_contains(l->forge, repo, buf_str(&r->commit), sha, &holds, &ferr) != status_ok) {
            pr_fail_forgejo(err, &ferr);
            return status_failed;
        }
        if (holds) {
            *found = r;
            return status_ok;
        }
    }
    return status_ok;
}

enum status pr_carries(const struct pr_look *l, str repo, str ref, str mod_path, str module, str version, bool *out,
                       struct pr_error *err) {
    *out = false;
    struct buf path;
    buf_init(&path, alloc_heap());
    pr_go_mod_of(mod_path, &path);
    struct buf data;
    buf_init(&data, alloc_heap());
    bool found = false;
    enum status s = pr_file_found(l, repo, ref, buf_str(&path), &data, &found, err);
    if (s == status_ok && found) {
        str have = pr_required(buf_str(&data), module);
        // A commit's pseudo-version names a GitHub module's commit, read only with GitHub's sign-in,
        // which isn't here: it never carries it (the Rust's pinned without GitHub).
        *out = have.len > 0 && !pr_match(pr_pattern_commit_tag, version, 0, nullptr, nullptr, nullptr) &&
               pr_go_at_least(have, version);
    }
    buf_drop(&data);
    buf_drop(&path);
    return s;
}

enum status pr_copied(const struct pr_look *l, str module, str version, bool *copied, struct buf *missing,
                      struct pr_error *err) {
    str repo;
    *copied = true;
    if (!pr_strip_prefix(module, STR("github.com/"), &repo) ||
        !pr_match(pr_pattern_commit_tag, version, 0, nullptr, nullptr, nullptr)) {
        return status_ok;
    }
    struct buf branch;
    buf_init(&branch, alloc_heap());
    struct forgejo_error ferr;
    enum status s = status_ok;
    if (forgejo_default_branch(l->forge, repo, &branch, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        if (pr_not_found(err)) {
            *copied = false;
            buf_put(missing, repo);
        } else {
            s = status_failed;
        }
    } else if (forgejo_contains(l->forge, repo, buf_str(&branch), version, copied, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        s = status_failed;
    }
    buf_drop(&branch);
    return s;
}

enum status pr_hand_run(const struct pr_look *l, str repo, str branch, bool *out, struct pr_error *err) {
    *out = false;
    struct buf data;
    buf_init(&data, alloc_heap());
    bool found = false;
    enum status s =
        pr_file_found(l, repo, branch, STR(PR_WORKFLOW_DIR PR_RELEASE_WORKFLOW), &data, &found, err);
    if (s != status_ok || !found) {
        buf_drop(&data);
        return s;
    }
    struct buf on;
    buf_init(&on, alloc_heap());
    pr_triggers(buf_str(&data), &on);
    str text = buf_str(&on);
    if (str_find(text, STR("workflow_dispatch")) < text.len) {
        size_t push = str_find(text, STR("push:"));
        if (push == text.len) {
            *out = true;
        } else {
            str rest = str_slice(text, push, text.len - push);
            size_t start = 0;
            str after = str_slice(rest, 5, rest.len - 5);
            if (pr_match(pr_pattern_next_trigger, after, 0, &start, nullptr, nullptr)) {
                rest = str_slice(rest, 0, 5 + start);
            }
            *out = str_find(rest, STR("paths")) < rest.len;
        }
    }
    buf_drop(&on);
    buf_drop(&data);
    return status_ok;
}

enum status pr_push_workflow(const struct pr_look *l, str repo, str branch, struct buf *workflow, bool *pushes,
                             struct pr_error *err) {
    *pushes = false;
    struct pr_repo_topics e = {0};
    bool listed = false;
    if (pr_look_suites(l, repo, &e, &listed, err) != status_ok) {
        pr_repo_topics_drop(&e);
        return status_failed;
    }
    if (listed && pr_publisher(&e).len > 0) {
        buf_put(workflow, pr_publisher(&e));
        *pushes = true;
        pr_repo_topics_drop(&e);
        return status_ok;
    }
    pr_repo_topics_drop(&e);
    struct forgejo_strings names = {0};
    struct forgejo_error ferr;
    if (forgejo_workflows(l->forge, repo, branch, &names, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        forgejo_list_drop(&decl_string, &names);
        return pr_not_found(err) ? status_ok : status_failed;
    }
    struct buf path;
    buf_init(&path, alloc_heap());
    struct buf data;
    buf_init(&data, alloc_heap());
    struct buf on;
    buf_init(&on, alloc_heap());
    enum status s = status_ok;
    for (size_t i = 0; i < names.len && s == status_ok; i++) {
        str name = buf_str(&names.items[i]);
        buf_clear(&path);
        buf_format(&path, PR_WORKFLOW_DIR "%.*s", (int)name.len, name.ptr);
        buf_clear(&data);
        if (forgejo_file(l->forge, repo, branch, buf_str(&path), &data, &ferr) != status_ok) {
            pr_fail_forgejo(err, &ferr);
            s = status_failed;
            break;
        }
        if (!pr_push_runs_on(buf_str(&data), branch)) {
            continue;
        }
        *pushes = true;
        buf_clear(&on);
        pr_triggers(buf_str(&data), &on);
        if (str_find(buf_str(&on), STR("workflow_dispatch")) < on.len) {
            buf_put(workflow, name);
            break;
        }
    }
    buf_drop(&on);
    buf_drop(&data);
    buf_drop(&path);
    forgejo_list_drop(&decl_string, &names);
    return s;
}

enum status pr_passed(const struct pr_look *l, const struct sproto_note *n, struct sproto_target *t, str run_url,
                      struct pr_error *err) {
    struct forgejo_release_list releases = {0};
    struct forgejo_error ferr;
    if (forgejo_releases(l->forge, buf_str(&t->repo), &releases, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        forgejo_list_drop(&forgejo_release_decl, &releases);
        return status_failed;
    }
    const struct forgejo_release *found = nullptr;
    enum status s = pr_holding(l, buf_str(&t->repo), buf_str(&n->merge), n->merged, &releases, &found, err);
    if (s == status_ok && found != nullptr) {
        pr_buf_set(&t->tag, buf_str(&found->tag));
        pr_buf_set(&t->release_url, buf_str(&found->html_url));
        t->released = !found->draft;
    } else if (s == status_ok) {
        t->released = true;
        t->followed = true;
        pr_buf_set(&t->unreleased, run_url);
    }
    forgejo_list_drop(&forgejo_release_decl, &releases);
    return s;
}

enum status pr_took_up(const struct pr_look *l, const struct sproto_note *n, struct sproto_target *t, str branch,
                       str unreleased, int64_t now, struct buf *problem, struct pr_error *err) {
    str repo = buf_str(&t->repo);
    bool hand_run = false;
    if (pr_hand_run(l, repo, branch, &hand_run, err) != status_ok) {
        return status_failed;
    }
    if (!hand_run) {
        struct buf workflow;
        buf_init(&workflow, alloc_heap());
        bool pushes = false;
        enum status s = pr_push_workflow(l, repo, branch, &workflow, &pushes, err);
        buf_drop(&workflow);
        if (s == status_ok && !pushes) {
            t->released = true;
            t->followed = true;
            pr_buf_set(&t->unreleased, unreleased);
        }
        return s;
    }
    struct forgejo_error ferr;
    if (forgejo_dispatch(l->forge, repo, STR(PR_RELEASE_WORKFLOW), branch, &ferr) != status_ok) {
        struct pr_error e;
        pr_fail_forgejo(&e, &ferr);
        pr_couldnt_start(n, repo, STR(PR_RELEASE_WORKFLOW), &e, problem);
        return status_ok;
    }
    t->started = now;
    pr_buf_set(&t->run, STR(PR_RELEASE_WORKFLOW));
    pr_buf_set(&t->retried, STR(""));
    return status_ok;
}

enum status pr_bump_refused(const struct pr_look *l, const struct sproto_note *n, const struct sproto_target *t,
                            str branch, str module, str version, struct buf *problem, struct pr_error *err) {
    if (!str_eq(buf_str(&n->host), STR(FORGEJO_HOST)) || sproto_note_commit(n)) {
        return status_ok;
    }
    struct forgejo_comment_list comments = {0};
    struct forgejo_error ferr;
    if (forgejo_comments(l->forge, buf_str(&n->repo), n->number, &comments, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        forgejo_list_drop(&forgejo_comment_decl, &comments);
        return status_failed;
    }
    // In anvil's name or merge-queue's while anvil switches from merge-queue's names (MQ-41;
    // forgejo-api's rollout readers).
    struct buf prefix;
    buf_init(&prefix, alloc_heap());
    buf_format(&prefix, "couldn't write %.*s's dependency bump for this change, so it doesn't take it yet: ",
               (int)t->repo.len, t->repo.ptr);
    bool refused = false;
    str why = STR("");
    for (size_t i = 0; i < comments.len; i++) {
        str said;
        str rest;
        if (forgejo_queue_said(buf_str(&comments.items[i].body), &said) &&
            pr_strip_prefix(said, buf_str(&prefix), &rest) &&
            forgejo_is_queue_user(buf_str(&comments.items[i].user.login))) {
            refused = true;
            why = rest;
        }
    }
    if (refused) {
        str name = pr_path_base(buf_str(&t->repo));
        struct buf wants;
        buf_init(&wants, alloc_heap());
        str base = pr_path_base(module);
        buf_format(&wants, "%.*s ", (int)base.len, base.ptr);
        pr_shown_version(version, &wants);
        struct sproto_notice x;
        sproto_notice_new(&x, alloc_heap(), STR("Dependency bump failed"), buf_str(&n->title), buf_str(&n->url));
        sproto_notice_text(&x, STR("repo"), name);
        sproto_notice_text(&x, STR("version"), buf_str(&wants));
        sproto_notice_text(&x, STR("anvil"), why);
        struct buf v;
        buf_init(&v, alloc_heap());
        sproto_code(branch, &v);
        buf_format(&v, " of %.*s requiring %.*s or newer", (int)name.len, name.ptr, (int)wants.len, wants.ptr);
        sproto_notice_row(&x, STR("waiting for"), buf_str(&v));
        buf_clear(&v);
        buf_format(&v, "a PR of %.*s's own moving its go.mod to %.*s %.*s, for what anvil's go command refused",
                   (int)name.len, name.ptr, (int)module.len, module.ptr, (int)version.len, version.ptr);
        sproto_notice_claude(&x, STR("fix"), buf_str(&v));
        sproto_notice_write(&x, problem);
        sproto_notice_drop(&x);
        buf_drop(&v);
        buf_drop(&wants);
    }
    buf_drop(&prefix);
    forgejo_list_drop(&forgejo_comment_decl, &comments);
    return status_ok;
}

// Says t's repo no longer requires the module it was listed to take up (ATT-52).
STATUS static enum status pr_left_module(const struct pr_look *l, const struct sproto_target *t, bool *out,
                                         struct pr_error *err) {
    str repo = buf_str(&t->repo);
    struct buf branch;
    buf_init(&branch, alloc_heap());
    struct forgejo_error ferr;
    if (forgejo_default_branch(l->forge, repo, &branch, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        buf_drop(&branch);
        return status_failed;
    }
    struct buf path;
    buf_init(&path, alloc_heap());
    pr_go_mod_of(buf_str(&t->mod_path), &path);
    struct buf data;
    buf_init(&data, alloc_heap());
    bool found = false;
    enum status s = pr_file_found(l, repo, buf_str(&branch), buf_str(&path), &data, &found, err);
    str module;
    str version;
    pr_needs_split(buf_str(&t->needs), &module, &version);
    *out = s == status_ok && (!found || pr_required(buf_str(&data), module).len == 0);
    buf_drop(&data);
    buf_drop(&path);
    buf_drop(&branch);
    return s;
}

// Whether anvil said on n, as itself, that it writes no repo's bump for the change.
static bool pr_said_no_bump(const struct forgejo_comment_list *comments) {
    for (size_t i = 0; i < comments->len; i++) {
        str said;
        if (forgejo_is_queue_user(buf_str(&comments->items[i].user.login)) &&
            forgejo_queue_said(buf_str(&comments->items[i].body), &said) && str_starts_with(said, STR(PR_NO_BUMP_SAID))) {
            return true;
        }
    }
    return false;
}

// Says t, a repo on the suites listed to take up the PR's own module at its release, is no target:
// anvil said on the PR that it writes no repo's bump for the change.
STATUS static enum status pr_no_bump(const struct pr_look *l, const struct sproto_note *n,
                                     const struct sproto_target *targets, size_t count, const struct sproto_target *t,
                                     bool *out, struct pr_error *err) {
    *out = false;
    if (!t->queue_bumps || t->released || !str_eq(buf_str(&n->host), STR(FORGEJO_HOST)) || sproto_note_commit(n)) {
        return status_ok;
    }
    const struct sproto_target *own = nullptr;
    for (size_t i = 0; i < count && own == nullptr; i++) {
        if (str_eq(buf_str(&targets[i].repo), buf_str(&n->repo)) && targets[i].needs.len == 0) {
            own = &targets[i];
        }
    }
    str module;
    str version;
    pr_needs_split(buf_str(&t->needs), &module, &version);
    if (own == nullptr || own->tag.len == 0 || !str_eq(version, buf_str(&own->tag))) {
        return status_ok;
    }
    struct forgejo_comment_list comments = {0};
    struct forgejo_error ferr;
    if (forgejo_comments(l->forge, buf_str(&n->repo), n->number, &comments, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        forgejo_list_drop(&forgejo_comment_decl, &comments);
        return status_failed;
    }
    bool said = pr_said_no_bump(&comments);
    forgejo_list_drop(&forgejo_comment_decl, &comments);
    if (!said) {
        return status_ok;
    }
    struct buf gomod;
    buf_init(&gomod, alloc_heap());
    bool found = false;
    enum status s = pr_file_found(l, buf_str(&own->repo), buf_str(&own->tag), STR("go.mod"), &gomod, &found, err);
    str groups[2] = {0};
    *out = s == status_ok && found && pr_match_groups(pr_pattern_module_line, buf_str(&gomod), groups, 2) &&
           str_eq(groups[1], module);
    buf_drop(&gomod);
    return s;
}

enum status pr_no_take_up(const struct pr_look *l, const struct sproto_note *n, const struct sproto_target *targets,
                          size_t count, const struct sproto_target *t, bool *out, struct pr_error *err) {
    *out = false;
    if (!t->queue_bumps || t->released || t->needs.len == 0) {
        return status_ok;
    }
    if (pr_no_bump(l, n, targets, count, t, out, err) != status_ok) {
        return status_failed;
    }
    if (*out) {
        return status_ok;
    }
    return pr_left_module(l, t, out, err);
}

// The take-up PR's notice headed head, with its update PR row. out is initialised here.
static void pr_take_up_notice(const struct sproto_note *n, str name, const struct forgejo_pr *pr, str head,
                              struct sproto_notice *out) {
    sproto_notice_new(out, alloc_heap(), head, buf_str(&n->title), buf_str(&n->url));
    struct buf v;
    buf_init(&v, alloc_heap());
    buf_format(&v, "%.*s ", (int)name.len, name.ptr);
    sproto_link(buf_str(&pr->title), buf_str(&pr->html_url), &v);
    sproto_notice_row(out, STR("update PR"), buf_str(&v));
    buf_drop(&v);
}

// A take-up PR Forgejo calls unmergeable once it has settled: started once more, then the session's.
static void pr_take_up_conflict(const struct pr_look *l, const struct sproto_note *n, struct sproto_target *t,
                                const struct forgejo_pr *pr, str branch, int64_t now, struct buf *problem) {
    str name = pr_path_base(buf_str(&t->repo));
    struct sproto_notice x;
    struct buf v;
    buf_init(&v, alloc_heap());
    if (t->retook.len > 0) {
        pr_take_up_notice(n, name, pr, STR("Dependency update conflicts again"), &x);
        sproto_notice_text(&x, STR("base"), branch);
        sproto_link(STR("the update PR before it"), buf_str(&t->retook), &v);
        buf_put(&v, STR(", which conflicted too"));
        sproto_notice_row(&x, STR("before"), buf_str(&v));
        sproto_notice_write(&x, problem);
        sproto_notice_drop(&x);
        buf_drop(&v);
        return;
    }
    struct forgejo_error ferr;
    if (forgejo_dispatch(l->forge, buf_str(&t->repo), buf_str(&t->run), branch, &ferr) != status_ok) {
        struct pr_error e;
        pr_fail_forgejo(&e, &ferr);
        str why = pr_error_text(&e);
        pr_take_up_notice(n, name, pr, STR("Dependency update conflicts"), &x);
        sproto_notice_text(&x, STR("base"), branch);
        buf_format(&v, "strip-owner couldn't start another: %.*s", (int)why.len, why.ptr);
        sproto_notice_text(&x, STR("restart"), buf_str(&v));
        sproto_notice_write(&x, problem);
        sproto_notice_drop(&x);
    } else {
        pr_buf_set(&t->retook, buf_str(&pr->html_url));
        t->started = now;
    }
    buf_drop(&v);
}

// Brings an open take-up PR level with its base where the base merges only such a PR.
STATUS static enum status pr_take_up_level(const struct pr_look *l, const struct sproto_note *n,
                                           struct sproto_target *t, const struct forgejo_pr *pr, str branch,
                                           struct buf *problem, struct pr_error *err) {
    str repo = buf_str(&t->repo);
    str head = buf_str(&pr->head.sha);
    struct forgejo_error ferr;
    bool blocks = false;
    int64_t behind = 0;
    if (str_eq(buf_str(&t->updated), head)) {
        return status_ok;
    }
    if (forgejo_blocks_outdated(l->forge, repo, branch, &blocks, &ferr) != status_ok ||
        (blocks && forgejo_behind(l->forge, repo, branch, head, &behind, &ferr) != status_ok)) {
        pr_fail_forgejo(err, &ferr);
        return status_failed;
    }
    if (!blocks || behind == 0) {
        return status_ok;
    }
    if (forgejo_update_branch(l->forge, repo, pr->number, &ferr) == status_ok) {
        pr_buf_set(&t->updated, head);
        return status_ok;
    }
    struct pr_error e;
    pr_fail_forgejo(&e, &ferr);
    // Merged or closed since it was read: its branch is gone, and so is the need.
    struct forgejo_pr again = {0};
    bool found = false;
    if (forgejo_pr_by_head(l->forge, repo, buf_str(&pr->head.ref), &again, &found, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        decl_drop(&forgejo_pr_decl, &again);
        return status_failed;
    }
    bool open = found && str_eq(buf_str(&again.state), STR("open"));
    decl_drop(&forgejo_pr_decl, &again);
    if (!open) {
        return status_ok;
    }
    str name = pr_path_base(repo);
    str why = pr_error_text(&e);
    struct sproto_notice x;
    pr_take_up_notice(n, name, pr, STR("Dependency update behind"), &x);
    struct buf v;
    buf_init(&v, alloc_heap());
    buf_format(&v, "%.*s, which merges only a PR level with it", (int)branch.len, branch.ptr);
    sproto_notice_text(&x, STR("base"), buf_str(&v));
    buf_clear(&v);
    buf_format(&v, "strip-owner couldn't bring it level: %.*s", (int)why.len, why.ptr);
    sproto_notice_text(&x, STR("update"), buf_str(&v));
    sproto_notice_write(&x, problem);
    sproto_notice_drop(&x);
    buf_drop(&v);
    return status_ok;
}

// Follows the PR the take-up run of a repo off the suites opened on deps/<run id> (PIPT-3), until
// its merge puts the module on main (FORGEJO-5).
STATUS static enum status pr_take_up(const struct pr_look *l, const struct sproto_note *n, struct sproto_target *t,
                                     int64_t run_id, str branch, int64_t now, struct buf *problem,
                                     struct pr_error *err) {
    str repo = buf_str(&t->repo);
    struct buf head;
    buf_init(&head, alloc_heap());
    buf_format(&head, "deps/%lld", (long long)run_id);
    struct forgejo_pr pr = {0};
    bool found = false;
    struct forgejo_error ferr;
    enum status s = forgejo_pr_by_head(l->forge, repo, buf_str(&head), &pr, &found, &ferr);
    buf_drop(&head);
    if (s != status_ok) {
        pr_fail_forgejo(err, &ferr);
    }
    // Closed by a newer take-up, or merged: main carries it on a later look.
    if (s != status_ok || !found || !str_eq(buf_str(&pr.state), STR("open"))) {
        decl_drop(&forgejo_pr_decl, &pr);
        return s;
    }
    if (!pr.mergeable && now - forgejo_unix(buf_str(&pr.created)) > PR_CONFLICT_SETTLE) {
        pr_take_up_conflict(l, n, t, &pr, branch, now, problem);
        decl_drop(&forgejo_pr_decl, &pr);
        return status_ok;
    }
    struct forgejo_status_list statuses = {0};
    if (forgejo_statuses(l->forge, repo, buf_str(&pr.head.sha), &statuses, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        s = status_failed;
    }
    struct buf failed;
    buf_init(&failed, alloc_heap());
    for (size_t i = 0; s == status_ok && i < statuses.len; i++) {
        str status = buf_str(&statuses.items[i].status);
        if (str_eq(status, STR("failure")) || str_eq(status, STR("error"))) {
            if (failed.len > 0) {
                buf_put(&failed, STR(", "));
            }
            buf_put(&failed, buf_str(&statuses.items[i].context));
        }
    }
    if (s == status_ok && failed.len > 0) {
        str name = pr_path_base(repo);
        struct sproto_notice x;
        pr_take_up_notice(n, name, &pr, STR("Dependency update failed"), &x);
        sproto_notice_text(&x, STR("failed"), buf_str(&failed));
        struct buf v;
        buf_init(&v, alloc_heap());
        sproto_code(branch, &v);
        buf_format(&v, " carrying the update, with %.*s's fix in a PR of its own", (int)name.len, name.ptr);
        sproto_notice_row(&x, STR("waiting for"), buf_str(&v));
        sproto_notice_write(&x, problem);
        sproto_notice_drop(&x);
        buf_drop(&v);
    } else if (s == status_ok) {
        s = pr_take_up_level(l, n, t, &pr, branch, problem, err);
    }
    buf_drop(&failed);
    forgejo_list_drop(&forgejo_status_decl, &statuses);
    decl_drop(&forgejo_pr_decl, &pr);
    return s;
}

// A failed run of t's own run: started once more (AGENT-240), then the session's to hear.
static void pr_started_failed(const struct pr_look *l, const struct sproto_note *n, struct sproto_target *t,
                              const struct forgejo_workflow_run *run, str branch, int64_t now, struct buf *problem) {
    struct sproto_notice x;
    struct buf v;
    buf_init(&v, alloc_heap());
    if (t->retried.len == 0) {
        struct forgejo_error ferr;
        if (forgejo_dispatch(l->forge, buf_str(&t->repo), buf_str(&t->run), branch, &ferr) == status_ok) {
            pr_buf_set(&t->retried, buf_str(&run->html_url));
            t->started = now;
            buf_drop(&v);
            return;
        }
        struct pr_error e;
        pr_fail_forgejo(&e, &ferr);
        pr_own_run(n, t, STR("failed and couldn't restart"), &x);
        sproto_link(STR("run"), buf_str(&run->html_url), &v);
        sproto_notice_row(&x, STR("failed"), buf_str(&v));
        sproto_notice_text(&x, STR("Forgejo"), pr_error_text(&e));
    } else {
        pr_own_run(n, t, STR("failed twice"), &x);
        sproto_link(STR("first run"), buf_str(&t->retried), &v);
        buf_put(&v, STR(", "));
        sproto_link(STR("second run"), buf_str(&run->html_url), &v);
        sproto_notice_row(&x, STR("failed"), buf_str(&v));
    }
    sproto_notice_write(&x, problem);
    sproto_notice_drop(&x);
    buf_drop(&v);
}

// A passed run of t's own run: a release settles; a bump is followed to its take-up.
STATUS static enum status pr_started_passed(const struct pr_look *l, const struct sproto_note *n,
                                            struct sproto_target *t, const struct forgejo_workflow_run *run,
                                            str branch, str module, str version, int64_t now, struct buf *problem,
                                            struct pr_error *err) {
    if (!str_eq(buf_str(&t->run), STR(PR_BUMP_WORKFLOW))) {
        if (module.len > 0) {
            return status_ok;
        }
        return pr_passed(l, n, t, buf_str(&run->html_url), err);
    }
    bool on_main = false;
    if (pr_carries(l, buf_str(&t->repo), branch, buf_str(&t->mod_path), module, version, &on_main, err) !=
        status_ok) {
        return status_failed;
    }
    if (!on_main) {
        return pr_take_up(l, n, t, run->id, branch, now, problem, err);
    }
    struct buf url = pr_buf_of(buf_str(&run->html_url));
    enum status s = pr_took_up(l, n, t, branch, buf_str(&url), now, problem, err);
    buf_drop(&url);
    return s;
}

enum status pr_started(const struct pr_look *l, const struct sproto_note *n, struct sproto_target *t, str branch,
                       str module, str version, int64_t now, struct buf *problem, struct pr_error *err) {
    struct forgejo_workflow_run_list all = {0};
    struct forgejo_error ferr;
    struct forgejo_moment since = {.secs = t->started - 60};
    if (forgejo_runs(l->forge, buf_str(&t->repo), buf_str(&t->run), since, &all, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        forgejo_list_drop(&forgejo_workflow_run_decl, &all);
        return status_failed;
    }
    const struct forgejo_workflow_run *run = nullptr;
    for (size_t i = 0; i < all.len && run == nullptr; i++) {
        if (!str_eq(buf_str(&all.items[i].html_url), buf_str(&t->retried))) {
            run = &all.items[i];
        }
    }
    if (run == nullptr) {
        forgejo_list_drop(&forgejo_workflow_run_decl, &all);
        return status_ok;
    }
    enum status s = status_ok;
    str status = buf_str(&run->status);
    if (str_eq(status, STR("failure"))) {
        pr_started_failed(l, n, t, run, branch, now, problem);
    } else if (str_eq(status, STR("cancelled"))) {
        struct sproto_notice x;
        pr_own_run(n, t, STR("cancelled"), &x);
        struct buf v;
        buf_init(&v, alloc_heap());
        sproto_link(STR("run"), buf_str(&run->html_url), &v);
        sproto_notice_row(&x, STR("cancelled"), buf_str(&v));
        sproto_notice_write(&x, problem);
        sproto_notice_drop(&x);
        buf_drop(&v);
    } else if (str_eq(status, STR("success"))) {
        s = pr_started_passed(l, n, t, run, branch, module, version, now, problem, err);
    }
    forgejo_list_drop(&forgejo_workflow_run_decl, &all);
    return s;
}

// --- The repos that take a release up ------------------------------------------------------------

static bool pr_targeted(const struct sproto_target *have, size_t count, str repo) {
    for (size_t i = 0; i < count; i++) {
        if (str_eq(buf_str(&have[i].repo), repo)) {
            return true;
        }
    }
    return false;
}

// A new target of more's, taking module up at version from mod_path.
static void pr_taker(struct sproto_delivery *more, str repo, str module, str version, str mod_path, bool queue_bumps,
                     int64_t now) {
    struct sproto_target *t = DECL_PUSH(more->targets, alloc_heap());
    pr_record_copy(&sproto_target_decl, &(struct sproto_target){0}, t);
    pr_buf_set(&t->repo, repo);
    buf_format(&t->needs, "%.*s %.*s", (int)module.len, module.ptr, (int)version.len, version.ptr);
    pr_buf_set(&t->mod_path, mod_path);
    t->queue_bumps = queue_bumps;
    t->since = now;
}

// Whether taker, a repo of the owner's, takes module up, and from which folder (appended to mod_path).
STATUS static enum status pr_takes(const struct pr_look *l, const struct forgejo_repo *r, str module, bool *takes,
                                   bool *listed, struct buf *mod_path, struct pr_error *err) {
    str taker = buf_str(&r->full_name);
    struct pr_repo_topics e = {0};
    pr_read_topics(r->topics.items, r->topics.len, &e);
    *listed = e.suites.len > 0;
    *takes = false;
    // A no-take-up repo's requirements move only by hand (AHT-257).
    bool skip = *listed && (!pr_has_suite(&e, STR("go")) || pr_has_topic(&e, STR("no-take-up")));
    pr_repo_topics_drop(&e);
    if (skip) {
        return status_ok;
    }
    struct buf branch;
    buf_init(&branch, alloc_heap());
    struct forgejo_error ferr;
    if (forgejo_default_branch(l->forge, taker, &branch, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        buf_drop(&branch);
        return status_failed;
    }
    struct buf data;
    buf_init(&data, alloc_heap());
    bool found = false;
    enum status s = status_ok;
    if (*listed) {
        s = pr_file_found(l, taker, buf_str(&branch), STR("go.mod"), &data, &found, err);
        *takes = s == status_ok && found && pr_required(buf_str(&data), module).len > 0;
        buf_put(mod_path, STR("."));
    } else {
        s = pr_file_found(l, taker, buf_str(&branch), STR(PR_WORKFLOW_DIR PR_BUMP_WORKFLOW), &data, &found, err);
        *takes = s == status_ok && found && pr_names(buf_str(&data), module);
        str groups[2] = {0};
        bool named = *takes && pr_match_groups(pr_pattern_go_mod_path, buf_str(&data), groups, 2);
        buf_put(mod_path, named ? groups[1] : STR("."));
    }
    buf_drop(&data);
    buf_drop(&branch);
    return s;
}

// The Forgejo repos of repo's owner that take up version of the module gomod declares: each on the
// Go suite whose go.mod requires the module (PIPT-34), or, off the suites, whose own dispatch.yml
// names it.
STATUS static enum status pr_takers(const struct pr_look *l, str repo, str gomod, str version,
                                    const struct sproto_target *have, size_t count, int64_t now,
                                    struct sproto_delivery *more, struct pr_error *err) {
    str groups[2] = {0};
    if (!pr_match_groups(pr_pattern_module_line, gomod, groups, 2)) {
        return status_ok;
    }
    str module = groups[1];
    struct buf owner;
    buf_init(&owner, alloc_heap());
    pr_path_dir(repo, &owner);
    struct forgejo_repo_list repos = {0};
    struct forgejo_error ferr;
    enum status s = forgejo_repos(l->forge, buf_str(&owner), &repos, &ferr);
    buf_drop(&owner);
    if (s != status_ok) {
        pr_fail_forgejo(err, &ferr);
        forgejo_list_drop(&forgejo_repo_decl, &repos);
        // A person's repos, not an organisation's: nothing bumps from them.
        return pr_not_found(err) ? status_ok : status_failed;
    }
    struct buf mod_path;
    buf_init(&mod_path, alloc_heap());
    for (size_t i = 0; i < repos.len && s == status_ok; i++) {
        str taker = buf_str(&repos.items[i].full_name);
        if (str_eq(taker, repo) || pr_targeted(have, count, taker)) {
            continue;
        }
        bool takes = false;
        bool listed = false;
        buf_clear(&mod_path);
        s = pr_takes(l, &repos.items[i], module, &takes, &listed, &mod_path, err);
        if (s == status_ok && takes) {
            pr_taker(more, taker, module, version, buf_str(&mod_path), listed, now);
        }
    }
    buf_drop(&mod_path);
    forgejo_list_drop(&forgejo_repo_decl, &repos);
    return s;
}

enum status pr_downstream(const struct pr_look *l, const struct sproto_target *t, const struct sproto_target *have,
                          size_t count, int64_t now, struct sproto_delivery *more, struct pr_error *err) {
    if (t->tag.len == 0) {
        return status_ok;
    }
    struct buf gomod;
    buf_init(&gomod, alloc_heap());
    bool found = false;
    enum status s = pr_file_found(l, buf_str(&t->repo), buf_str(&t->tag), STR("go.mod"), &gomod, &found, err);
    if (s == status_ok && found) {
        s = pr_takers(l, buf_str(&t->repo), buf_str(&gomod), buf_str(&t->tag), have, count, now, more, err);
    }
    buf_drop(&gomod);
    return s;
}
