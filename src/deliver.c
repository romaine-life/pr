// Following a merged PR to delivered (deliver.go, AHT-69): one look at a delivery records what has
// arrived, starts what nobody else will, and says what the session has to hear. Each target is a
// repo the change has to reach: the PR's own, and each that takes its module up.
#include "internal.h"

#include <work_items_app.h>

// The bump workflow before anvil wrote the bumps (MQ-8): a target started on it waits for main now.
#define PR_OLD_SUITE_BUMP "go/dependencies.yml"
// The default suite's push run, which a release waits for like a workflow of the repo's own.
#define PR_DEFAULT_SUITE_PUSH "default/ci.yml"

void pr_needs_split(str needs, str *module, str *version) {
    if (!pr_cut(needs, STR(" "), module, version)) {
        *module = needs;
        *version = STR("");
    }
}

void pr_with_facts(str problem, const struct sproto_target *t, struct buf *out) {
    struct buf does;
    buf_init(&does, alloc_heap());
    struct buf then;
    buf_init(&then, alloc_heap());
    sproto_target_facts(t, &does, &then);
    struct sproto_row rows[] = {{STR("this step"), buf_str(&does)}, {STR("then"), buf_str(&then)}};
    sproto_with_claude(problem, rows, 2, out);
    buf_drop(&then);
    buf_drop(&does);
}

void pr_own_run(const struct sproto_note *n, const struct sproto_target *t, str how, struct sproto_notice *out) {
    struct buf v;
    buf_init(&v, alloc_heap());
    buf_format(&v, "Run %.*s", (int)how.len, how.ptr);
    sproto_notice_new(out, alloc_heap(), buf_str(&v), buf_str(&n->title), buf_str(&n->url));
    buf_clear(&v);
    buf_put(&v, pr_path_base(buf_str(&t->repo)));
    buf_put_byte(&v, ' ');
    sproto_code(buf_str(&t->run), &v);
    buf_put(&v, STR(", started by strip-owner"));
    sproto_notice_row(out, STR("run"), buf_str(&v));
    buf_drop(&v);
}

void pr_couldnt_start(const struct sproto_note *n, str repo, str workflow, const struct pr_error *e, struct buf *out) {
    struct sproto_notice x;
    sproto_notice_new(&x, alloc_heap(), STR("Couldn't start run"), buf_str(&n->title), buf_str(&n->url));
    struct buf v;
    buf_init(&v, alloc_heap());
    buf_put(&v, pr_path_base(repo));
    buf_put_byte(&v, ' ');
    sproto_code(workflow, &v);
    sproto_notice_row(&x, STR("run"), buf_str(&v));
    sproto_notice_text(&x, STR("Forgejo"), pr_error_text(e));
    sproto_notice_write(&x, out);
    sproto_notice_drop(&x);
    buf_drop(&v);
}

void pr_rerun_command(const struct sproto_note *n, struct buf *out) {
    struct buf cmd;
    buf_init(&cmd, alloc_heap());
    buf_format(&cmd, "strip-owner rerun %.*s --reason \"<what failed>\"", (int)n->url.len, n->url.ptr);
    sproto_code(buf_str(&cmd), out);
    buf_drop(&cmd);
}

void pr_no_cr(str s, struct buf *out) {
    for (size_t i = 0; i < s.len; i++) {
        if (s.ptr[i] != '\r') {
            buf_put_byte(out, s.ptr[i]);
        }
    }
}

// --- The release ---------------------------------------------------------------------------------

// What a complete draft whose runs all passed waits on where a landing's batch was to publish it:
// nothing while anvil's delivery status holds it, and where that status failed, the batch's word.
static void pr_batch_unpublished(const struct sproto_note *n, const struct sproto_target *t,
                                 const struct forgejo_release *r, const struct forgejo_status_list *statuses,
                                 struct buf *out) {
    const struct forgejo_status *s = pr_batch_status(statuses);
    if (s == nullptr) {
        return;
    }
    str status = buf_str(&s->status);
    if (str_eq(status, STR("pending")) || str_eq(status, STR("success"))) {
        return;
    }
    struct sproto_notice x;
    sproto_notice_new(&x, alloc_heap(), STR("Release unpublished"), buf_str(&n->title), buf_str(&n->url));
    struct buf v;
    buf_init(&v, alloc_heap());
    buf_put(&v, pr_path_base(buf_str(&t->repo)));
    buf_put_byte(&v, ' ');
    sproto_link(buf_str(&r->tag), buf_str(&r->html_url), &v);
    buf_put(&v, STR(", still a draft"));
    sproto_notice_row(&x, STR("release"), buf_str(&v));
    sproto_notice_text(&x, STR("commit"), pr_short(buf_str(&r->commit)));
    buf_clear(&v);
    pr_batch_link(s, &v);
    sproto_notice_row(&x, STR("batch"), buf_str(&v));
    sproto_notice_text(&x, STR("anvil"), buf_str(&s->description));
    sproto_notice_row(&x, STR("waiting for"), STR("a published release holding the change"));
    int64_t number = pr_batch_run(s);
    if (number != 0) {
        struct buf page;
        buf_init(&page, alloc_heap());
        pr_run_page(STR(PR_SUITES_REPO), number, &page);
        struct buf cmd;
        buf_init(&cmd, alloc_heap());
        buf_format(&cmd, "pull-request logs %.*s --job %s", (int)page.len, page.ptr, SPROTO_JOB_DELIVER);
        buf_clear(&v);
        sproto_code(buf_str(&cmd), &v);
        sproto_notice_claude(&x, STR("log"), buf_str(&v));
        buf_drop(&cmd);
        buf_drop(&page);
    }
    sproto_notice_claude(&x, STR("rerun"),
                         STR("its release run, run again on Forgejo, which publishes and delivers it itself now that "
                             "anvil no longer holds it, for a fault outside the change"));
    sproto_notice_write(&x, out);
    sproto_notice_drop(&x);
    buf_drop(&v);
}

// The failed runs among runs and those the statuses name, as draft_release keeps them; *going when
// one is still going.
STATUS static enum status pr_draft_failed(const struct pr_look *l, str repo, struct forgejo_run_list *runs,
                                          const struct forgejo_status_list *statuses, struct pr_failed_runs *out,
                                          bool *going, struct pr_error *err) {
    struct pr_failed_runs failed = {0};
    pr_failed_runs(repo, statuses, &failed);
    *going = false;
    for (size_t i = 0; i < runs->len && !*going; i++) {
        const struct forgejo_run *run = &runs->items[i];
        const struct pr_failed_run *f = pr_failed_run_of(&failed, run->index);
        bool dead = f != nullptr && f->dead;
        if (str_eq(buf_str(&run->status), STR("cancelled")) || dead) {
            continue;
        }
        if (!forgejo_run_over(run)) {
            *going = true;
        } else if (str_eq(buf_str(&run->status), STR("failure")) && f == nullptr) {
            pr_failed_runs_push(&failed, repo, run->index, false);
        }
    }
    enum status s = status_ok;
    for (size_t i = 0; i < failed.len && !*going && s == status_ok; i++) {
        const struct pr_failed_run *f = &failed.items[i];
        struct forgejo_run state = {0};
        s = pr_run_state(l, repo, f->number, runs, &state, err);
        if (s == status_ok && (f->dead || !str_eq(buf_str(&state.status), STR("cancelled")))) {
            pr_failed_runs_push(out, repo, f->number, f->dead);
        }
        decl_drop(&forgejo_run_decl, &state);
    }
    pr_failed_runs_drop(&failed);
    pr_failed_runs_sort(out);
    return s;
}

// What a release still a draft waits on: its run publishing it, or, when that run failed, the
// failure, which no event will move on from (FORGEJO-56).
STATUS static enum status pr_draft_release(const struct pr_look *l, const struct sproto_note *n,
                                           const struct sproto_target *t, const struct forgejo_release *r,
                                           struct buf *out, struct pr_error *err) {
    str repo = buf_str(&t->repo);
    str commit = buf_str(&r->commit);
    if (commit.len == 0) {
        return status_ok;
    }
    struct forgejo_status_list statuses = {0};
    if (pr_merge_statuses(l, repo, commit, &statuses, err) != status_ok) {
        forgejo_list_drop(&forgejo_status_decl, &statuses);
        return status_failed;
    }
    int64_t pending = 0;
    int64_t failing = 0;
    int64_t neutral = 0;
    pr_tally(&statuses, &pending, &failing, &neutral);
    if (pending > 0) {
        forgejo_list_drop(&forgejo_status_decl, &statuses);
        return status_ok;
    }
    // The run publishing it can be one a workflow_dispatch started, which leaves no status on the
    // commit, and a run a newer one replaced is no failure (AGT-81).
    struct forgejo_run_list runs = {0};
    struct forgejo_error ferr;
    enum status s = forgejo_commit_runs(l->forge, repo, commit, &runs, &ferr);
    if (s != status_ok) {
        pr_fail_forgejo(err, &ferr);
    }
    for (size_t i = 0; s == status_ok && i < runs.len; i++) {
        if (runs.items[i].index == 0) {
            runs.items[i].index = pr_page_number(buf_str(&runs.items[i].html_url));
        }
    }
    struct pr_failed_runs failed = {0};
    bool going = false;
    if (s == status_ok) {
        s = pr_draft_failed(l, repo, &runs, &statuses, &failed, &going, err);
    }
    if (s == status_ok && !going && failed.len == 0) {
        pr_batch_unpublished(n, t, r, &statuses, out);
    } else if (s == status_ok && !going) {
        struct sproto_notice x;
        sproto_notice_new(&x, alloc_heap(), STR("Release unpublished"), buf_str(&n->title), buf_str(&n->url));
        struct buf v;
        buf_init(&v, alloc_heap());
        buf_put(&v, pr_path_base(repo));
        buf_put_byte(&v, ' ');
        sproto_link(buf_str(&r->tag), buf_str(&r->html_url), &v);
        buf_put(&v, STR(", still a draft"));
        sproto_notice_row(&x, STR("release"), buf_str(&v));
        sproto_notice_text(&x, STR("commit"), pr_short(commit));
        buf_clear(&v);
        pr_run_links(&failed, &v);
        sproto_notice_row(&x, STR("failed"), buf_str(&v));
        sproto_notice_row(&x, STR("waiting for"), STR("a published release holding the change"));
        struct buf cmd;
        buf_init(&cmd, alloc_heap());
        buf_format(&cmd, "pull-request logs %.*s", (int)failed.items[0].url.len, failed.items[0].url.ptr);
        buf_clear(&v);
        sproto_code(buf_str(&cmd), &v);
        sproto_notice_claude(&x, STR("log"), buf_str(&v));
        if (str_eq(repo, buf_str(&n->repo)) && str_eq(commit, buf_str(&n->merge))) {
            // strip-owner reruns the failed runs on the PR's own merge commit (rerun).
            buf_clear(&v);
            pr_rerun_command(n, &v);
            buf_put(&v, STR(", for a fault outside the change, such as Forgejo's or a runner's"));
            sproto_notice_claude(&x, STR("rerun"), buf_str(&v));
        } else {
            sproto_notice_claude(&x, STR("rerun"),
                                 STR("the failed run, run again on Forgejo, for a fault outside the change, such as "
                                     "Forgejo's or a runner's"));
        }
        sproto_notice_write(&x, out);
        sproto_notice_drop(&x);
        buf_drop(&cmd);
        buf_drop(&v);
    }
    pr_failed_runs_drop(&failed);
    forgejo_list_drop(&forgejo_run_decl, &runs);
    forgejo_list_drop(&forgejo_status_decl, &statuses);
    return s;
}

// What the session hears of a failed run on the merge commit (AHT-139). A failure read from before
// strip-owner's rerun is the rerun's to settle.
static void pr_release_failed(const struct sproto_note *n, const struct sproto_target *t, str branch,
                              const struct pr_failed_runs *failed, struct buf *out) {
    if (t->reran > 0 && n->released < t->reran) {
        return;
    }
    struct sproto_notice x;
    sproto_notice_new(&x, alloc_heap(), t->reran > 0 ? STR("Release failed again") : STR("Release failed"),
                      buf_str(&n->title), buf_str(&n->url));
    sproto_notice_text(&x, STR("commit"), pr_short(buf_str(&n->merge)));
    struct buf v;
    buf_init(&v, alloc_heap());
    pr_run_links(failed, &v);
    sproto_notice_row(&x, STR("failed"), buf_str(&v));
    if (t->reran > 0) {
        sproto_notice_text(&x, STR("reran for"), buf_str(&t->rerun_why));
    }
    buf_clear(&v);
    buf_put(&v, STR("a release holding the change, or a run on "));
    sproto_code(branch, &v);
    buf_put(&v, STR(" passing at a commit holding it"));
    sproto_notice_row(&x, STR("waiting for"), buf_str(&v));
    if (failed->len > 0) {
        struct buf cmd;
        buf_init(&cmd, alloc_heap());
        buf_format(&cmd, "pull-request logs %.*s", (int)failed->items[0].url.len, failed->items[0].url.ptr);
        buf_clear(&v);
        sproto_code(buf_str(&cmd), &v);
        sproto_notice_claude(&x, STR("log"), buf_str(&v));
        buf_drop(&cmd);
    }
    buf_clear(&v);
    pr_rerun_command(n, &v);
    buf_put(&v, STR(", for a fault outside the change, such as a runner's"));
    sproto_notice_claude(&x, STR("rerun"), buf_str(&v));
    sproto_notice_claude(&x, STR("fix"), STR("a new PR, for a fault in the change"));
    sproto_notice_write(&x, out);
    sproto_notice_drop(&x);
    buf_drop(&v);
}

// Whether one of the statuses belongs to the workflow file name, shown as title.
static bool pr_status_of_workflow(const struct forgejo_status_list *statuses, str title, str name) {
    str bare = name;
    str rest;
    if (pr_strip_suffix(bare, STR(".yml"), &rest)) {
        bare = rest;
    }
    if (pr_strip_suffix(bare, STR(".yaml"), &rest)) {
        bare = rest;
    }
    for (size_t i = 0; i < statuses->len; i++) {
        str w = pr_workflow_of(&statuses->items[i]);
        if (str_eq(w, title) || str_eq(w, name) || str_eq(w, bare)) {
            return true;
        }
    }
    return false;
}

// A workflow of repo's own that a push to branch runs and that has no job on sha yet, appended to
// out, nothing for none (AGT-57); the default suite's push run is waited for the same way
// (PIPT-85). A workflow with a paths filter may rightly not run, so it isn't waited for.
STATUS static enum status pr_unseen_push_run(const struct pr_look *l, str repo, str branch, str sha, struct buf *out,
                                             struct pr_error *err) {
    struct forgejo_run_list runs = {0};
    struct forgejo_error ferr;
    if (forgejo_commit_runs(l->forge, repo, sha, &runs, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        forgejo_list_drop(&forgejo_run_decl, &runs);
        return status_failed;
    }
    for (size_t i = 0; i < runs.len && out->len == 0; i++) {
        const struct forgejo_run *run = &runs.items[i];
        if (str_eq(buf_str(&run->workflow), STR(PR_DEFAULT_SUITE_PUSH)) && str_eq(buf_str(&run->event), STR("push")) &&
            !forgejo_run_over(run)) {
            buf_put(out, buf_str(&run->workflow));
        }
    }
    forgejo_list_drop(&forgejo_run_decl, &runs);
    if (out->len > 0) {
        return status_ok;
    }
    struct forgejo_strings names = {0};
    if (forgejo_workflows(l->forge, repo, branch, &names, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        forgejo_list_drop(&decl_string, &names);
        return pr_not_found(err) ? status_ok : status_failed;
    }
    struct forgejo_status_list statuses = {0};
    bool read = false;
    struct buf data;
    buf_init(&data, alloc_heap());
    struct buf body;
    buf_init(&body, alloc_heap());
    struct buf path;
    buf_init(&path, alloc_heap());
    enum status s = status_ok;
    for (size_t i = 0; i < names.len && s == status_ok && out->len == 0; i++) {
        str name = buf_str(&names.items[i]);
        buf_clear(&path);
        buf_format(&path, PR_WORKFLOW_DIR "%.*s", (int)name.len, name.ptr);
        buf_clear(&data);
        if (forgejo_file(l->forge, repo, branch, buf_str(&path), &data, &ferr) != status_ok) {
            pr_fail_forgejo(err, &ferr);
            s = status_failed;
            break;
        }
        buf_clear(&body);
        pr_no_cr(buf_str(&data), &body);
        if (!pr_push_runs_on(buf_str(&body), branch) || pr_push_path_filtered(buf_str(&body))) {
            continue;
        }
        if (!read) {
            if (forgejo_statuses(l->forge, repo, sha, &statuses, &ferr) != status_ok) {
                pr_fail_forgejo(err, &ferr);
                s = status_failed;
                break;
            }
            read = true;
        }
        if (!pr_status_of_workflow(&statuses, pr_workflow_title(buf_str(&body), name), name)) {
            buf_put(out, name);
        }
    }
    buf_drop(&path);
    buf_drop(&body);
    buf_drop(&data);
    forgejo_list_drop(&forgejo_status_decl, &statuses);
    forgejo_list_drop(&decl_string, &names);
    return s;
}

// Sets t's release to r: its tag, page and whether it is published.
static void pr_released_as(struct sproto_target *t, const struct forgejo_release *r) {
    pr_buf_set(&t->tag, buf_str(&r->tag));
    pr_buf_set(&t->release_url, buf_str(&r->html_url));
    t->released = !r->draft;
}

// The release that already carries the change into t's repo, nullptr for none yet.
STATUS static enum status pr_release_found(const struct pr_look *l, const struct sproto_note *n,
                                           const struct sproto_target *t, str module, str version,
                                           const struct forgejo_release_list *releases,
                                           const struct forgejo_release **found, struct pr_error *err) {
    *found = nullptr;
    if (module.len == 0) {
        return pr_holding(l, buf_str(&t->repo), buf_str(&n->merge), n->merged, releases, found, err);
    }
    if (releases->len == 0) {
        return status_ok;
    }
    const struct forgejo_release *newest = &releases->items[0];
    bool carries = false;
    if (pr_carries(l, buf_str(&t->repo), buf_str(&newest->tag), buf_str(&t->mod_path), module, version, &carries,
                   err) != status_ok) {
        return status_failed;
    }
    *found = carries ? newest : nullptr;
    return status_ok;
}

// The workflow to start for a target taking module up (start), or what it hears; *settled where it
// is settled without one.
STATUS static enum status pr_take_up_start(const struct pr_look *l, const struct sproto_note *n,
                                           struct sproto_target *t, str branch, str module, str version, int64_t now,
                                           struct buf *start, bool *settled, struct buf *out, struct pr_error *err) {
    str repo = buf_str(&t->repo);
    struct pr_repo_topics e = {0};
    bool listed = false;
    bool on_main = false;
    *settled = false;
    enum status s = pr_look_suites(l, repo, &e, &listed, err);
    pr_repo_topics_drop(&e);
    if (s == status_ok) {
        s = pr_carries(l, repo, branch, buf_str(&t->mod_path), module, version, &on_main, err);
    }
    if (s != status_ok) {
        return s;
    }
    if (listed) {
        // A repo on the suites takes the module up by anvil's bump (MQ-8), read on each look.
        *settled = true;
        if (on_main) {
            return pr_took_up(l, n, t, branch, STR(""), now, out, err);
        }
        return pr_bump_refused(l, n, t, branch, module, version, out, err);
    }
    if (on_main) {
        // The bump is in; only its release is missing.
        buf_put(start, STR(PR_RELEASE_WORKFLOW));
        return status_ok;
    }
    bool copied = false;
    struct buf missing;
    buf_init(&missing, alloc_heap());
    s = pr_copied(l, module, version, &copied, &missing, err);
    if (s == status_ok && copied) {
        buf_put(start, STR(PR_BUMP_WORKFLOW));
    } else if (s == status_ok && missing.len > 0) {
        struct sproto_notice x;
        sproto_notice_new(&x, alloc_heap(), STR("Forgejo copy missing"), buf_str(&n->title), buf_str(&n->url));
        struct buf v;
        buf_init(&v, alloc_heap());
        buf_format(&v, "%.*s, not on Forgejo", (int)missing.len, missing.ptr);
        sproto_notice_text(&x, STR("repo"), buf_str(&v));
        sproto_notice_text(&x, STR("version"), pr_short(version));
        buf_clear(&v);
        buf_put(&v, STR("a Forgejo copy of "));
        sproto_code(buf_str(&missing), &v);
        buf_put(&v, STR(", which the take-up reads from"));
        sproto_notice_row(&x, STR("waiting for"), buf_str(&v));
        sproto_notice_write(&x, out);
        sproto_notice_drop(&x);
        buf_drop(&v);
    }
    buf_drop(&missing);
    return s;
}

// The workflow to start for the PR's own repo (start), where nothing released the merge; *settled
// where the look ends without one.
STATUS static enum status pr_own_start(const struct pr_look *l, const struct sproto_note *n, struct sproto_target *t,
                                       str branch, str release, int64_t now, struct buf *start, bool *settled,
                                       struct pr_error *err) {
    str repo = buf_str(&t->repo);
    str merge = buf_str(&n->merge);
    bool hand_run = false;
    *settled = false;
    if (pr_hand_run(l, repo, branch, &hand_run, err) != status_ok) {
        return status_failed;
    }
    if (hand_run) {
        buf_put(start, STR(PR_RELEASE_WORKFLOW));
        return status_ok;
    }
    enum status s = status_ok;
    if (str_eq(release, STR(SPROTO_CHECK_PASSED))) {
        // Every run the merge started passed and none released it, and no release waits to be
        // started: the repo doesn't release, so its main CI passing is the delivery (AHT-71), once
        // every run of its own has shown (AGT-57).
        *settled = true;
        if (t->held.len == 0 && merge.len > 0) {
            struct buf unseen;
            buf_init(&unseen, alloc_heap());
            s = pr_unseen_push_run(l, repo, branch, merge, &unseen, err);
            bool waiting = unseen.len > 0;
            buf_drop(&unseen);
            if (s != status_ok || waiting) {
                return s;
            }
            // What the runs said they delivered (SO-4).
            struct buf delivered;
            buf_init(&delivered, alloc_heap());
            struct buf page;
            buf_init(&page, alloc_heap());
            s = pr_main_delivered(l, repo, merge, &delivered, &page, err);
            if (s == status_ok) {
                pr_buf_set(&t->delivered, buf_str(&delivered));
                pr_buf_set(&t->delivered_run, buf_str(&page));
            }
            buf_drop(&page);
            buf_drop(&delivered);
            if (s != status_ok) {
                return s;
            }
        }
        t->released = true;
        t->followed = true;
        return status_ok;
    }
    if (release.len == 0 && merge.len > 0) {
        // Its merge commit got no run in the time one starts. Where a push runs a workflow, the
        // runner dropped it (TMUX-114), and that workflow, started again on the branch, runs as the
        // push would have. Where nothing runs on a push, the merge is the delivery.
        bool pushes = false;
        s = pr_push_workflow(l, repo, branch, start, &pushes, err);
        if (s == status_ok && !pushes) {
            *settled = true;
            t->released = true;
            t->followed = true;
            t->since = now;
        }
    }
    return s;
}

// Where the merge's release run failed, what carries the change instead (SO-4); *settled where the
// look ends here, out getting what the session hears.
STATUS static enum status pr_release_carried(const struct pr_look *l, const struct sproto_note *n,
                                             struct sproto_target *t, str branch, int64_t now, struct buf *release,
                                             bool *settled, struct buf *out, struct pr_error *err) {
    struct forgejo_status_list statuses = {0};
    str repo = buf_str(&n->repo);
    str merge = buf_str(&n->merge);
    *settled = false;
    enum status s = pr_merge_statuses(l, repo, merge, &statuses, err);
    struct buf held;
    buf_init(&held, alloc_heap());
    bool going = false;
    struct pr_failed_runs failed = {0};
    if (s == status_ok) {
        // A failed or cancelled run is carried only by a run of its workflow that did its work
        // (SO-4); a run cancelled because a newer one replaced it failed nothing (AGT-81).
        s = pr_carried(l, repo, branch, merge, &statuses, &held, &going, &failed, err);
    }
    if (s == status_ok && held.len == 0) {
        *settled = true;
        if (failed.len > 0) {
            pr_release_failed(n, t, branch, &failed, out);
        }
        // Else still going, or nothing has replaced a cancelled run yet.
    } else if (s == status_ok) {
        // What holds it stands in for the failed run, as if that had passed now.
        pr_buf_set(&t->held, buf_str(&held));
        t->since = now;
        pr_buf_set(release, STR(SPROTO_CHECK_PASSED));
    }
    pr_failed_runs_drop(&failed);
    buf_drop(&held);
    forgejo_list_drop(&forgejo_status_decl, &statuses);
    return s;
}

// Whether the PR's own repo has nothing to release: on the suites, whose suites run nothing on a
// push, and keeping no workflow of its own that does; its merge is then the delivery.
STATUS static enum status pr_nothing_to_release(const struct pr_look *l, str repo, str branch, bool *out,
                                                struct pr_error *err) {
    struct pr_repo_topics e = {0};
    bool listed = false;
    *out = false;
    enum status s = pr_look_suites(l, repo, &e, &listed, err);
    if (s == status_ok && listed && !pr_pushes(&e)) {
        struct buf workflow;
        buf_init(&workflow, alloc_heap());
        bool own = false;
        s = pr_push_workflow(l, repo, branch, &workflow, &own, err);
        *out = s == status_ok && !own;
        buf_drop(&workflow);
    }
    pr_repo_topics_drop(&e);
    return s;
}

// Looks for the release that carries the change into t's repo, and starts it where nothing else
// will; out gets what the session hears.
STATUS static enum status pr_look_for_release(const struct pr_look *l, const struct sproto_note *n, struct sproto_target *t,
                                     int64_t now, struct buf *out, struct pr_error *err) {
    str module;
    str version;
    pr_needs_split(buf_str(&t->needs), &module, &version);
    str repo = buf_str(&t->repo);
    struct forgejo_release_list releases = {0};
    struct forgejo_error ferr;
    if (forgejo_releases(l->forge, repo, &releases, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        forgejo_list_drop(&forgejo_release_decl, &releases);
        return status_failed;
    }
    const struct forgejo_release *found = nullptr;
    enum status s = pr_release_found(l, n, t, module, version, &releases, &found, err);
    if (s != status_ok || found != nullptr) {
        if (found != nullptr) {
            pr_released_as(t, found);
            if (found->draft) {
                s = pr_draft_release(l, n, t, found, out, err);
            }
        }
        forgejo_list_drop(&forgejo_release_decl, &releases);
        return s;
    }
    forgejo_list_drop(&forgejo_release_decl, &releases);
    struct buf branch;
    buf_init(&branch, alloc_heap());
    if (forgejo_default_branch(l->forge, repo, &branch, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        buf_drop(&branch);
        return status_failed;
    }
    if (str_eq(buf_str(&t->run), STR(PR_OLD_SUITE_BUMP))) {
        // Started before anvil wrote the bumps: main is what is waited for now.
        t->started = 0;
        pr_buf_set(&t->run, STR(""));
        pr_buf_set(&t->retried, STR(""));
        pr_buf_set(&t->retook, STR(""));
        pr_buf_set(&t->updated, STR(""));
    }
    if (t->started > 0) {
        s = pr_started(l, n, t, buf_str(&branch), module, version, now, out, err);
        buf_drop(&branch);
        return s;
    }
    struct buf release = pr_buf_of(buf_str(&n->release));
    struct buf start;
    buf_init(&start, alloc_heap());
    bool settled = false;
    if (module.len == 0 && str_eq(buf_str(&release), STR(SPROTO_CHECK_FAILED))) {
        s = pr_release_carried(l, n, t, buf_str(&branch), now, &release, &settled, out, err);
    }
    if (s == status_ok && !settled && module.len == 0) {
        bool nothing = false;
        s = pr_nothing_to_release(l, repo, buf_str(&branch), &nothing, err);
        if (s == status_ok && nothing) {
            // Nothing ran, so the time from the merge to this look is no step's.
            t->released = true;
            t->followed = true;
            t->since = now;
            settled = true;
        }
    }
    if (s == status_ok && !settled) {
        s = module.len > 0
                ? pr_take_up_start(l, n, t, buf_str(&branch), module, version, now, &start, &settled, out, err)
                : pr_own_start(l, n, t, buf_str(&branch), buf_str(&release), now, &start, &settled, err);
    }
    if (s == status_ok && !settled && start.len > 0) {
        if (forgejo_dispatch(l->forge, repo, buf_str(&start), buf_str(&branch), &ferr) != status_ok) {
            struct pr_error e;
            pr_fail_forgejo(&e, &ferr);
            pr_couldnt_start(n, repo, buf_str(&start), &e, out);
        } else {
            t->started = now;
            pr_buf_set(&t->run, buf_str(&start));
        }
    }
    buf_drop(&start);
    buf_drop(&release);
    buf_drop(&branch);
    return s;
}

// --- The work package ----------------------------------------------------------------------------

enum status pr_ticket_of(const struct pr_look *l, const struct sproto_note *n, struct buf *out, struct pr_error *err) {
    if (sproto_note_commit(n)) {
        // A commit has no description to link one.
        return status_ok;
    }
    if (!str_eq(buf_str(&n->host), STR(FORGEJO_HOST)) || l->forge == nullptr) {
        // GitHub's PRs aren't read here: gh is gone, and with it the GitHub look.
        struct buf key;
        buf_init(&key, alloc_heap());
        sproto_note_key(n, &key);
        pr_fail(err, pr_other, "no sign-in to read %.*s", (int)key.len, key.ptr);
        buf_drop(&key);
        return status_failed;
    }
    struct forgejo_pr p = {0};
    struct forgejo_error ferr;
    if (forgejo_pr(l->forge, buf_str(&n->repo), n->number, &p, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        decl_drop(&forgejo_pr_decl, &p);
        return status_failed;
    }
    size_t start = 0;
    size_t end = 0;
    str body = buf_str(&p.body);
    if (wi_used()) {
        // ix's own work item, whichever way its address was written.
        struct forgejo_strings ids = {0};
        pr_ticket_ids(body, &ids);
        if (ids.len > 0) {
            buf_format(out, WI_LINK "%.*s", (int)ids.items[0].len, ids.items[0].ptr);
        }
        forgejo_list_drop(&decl_string, &ids);
    } else if (pr_match(pr_pattern_work_package, body, 0, &start, &end, nullptr)) {
        buf_put(out, str_slice(body, start, end - start));
    }
    decl_drop(&forgejo_pr_decl, &p);
    return status_ok;
}

// The work package the PR's description links, which the delivered post names (ATC-155); "" for a
// description linking none, or one that can't be read.
static void pr_ticket(const struct pr_look *l, const struct sproto_note *n, struct buf *out) {
    struct pr_error e;
    struct buf got;
    buf_init(&got, alloc_heap());
    if (pr_ticket_of(l, n, &got, &e) != status_ok) {
        struct buf key;
        buf_init(&key, alloc_heap());
        sproto_note_key(n, &key);
        struct logline_field fields[] = {{STR("pr"), buf_str(&key)}, {STR("err"), pr_error_text(&e)}};
        pr_warn(STR("work package read failed"), fields, 2);
        buf_drop(&key);
        buf_clear(&got);
    }
    pr_buf_set(out, buf_str(&got));
    buf_drop(&got);
}

// --- One look ------------------------------------------------------------------------------------

// What one look has gathered: the problems the session hears, each a post of its own, and the
// steps that took time of ours.
struct pr_gathered {
    struct forgejo_strings problems;
    struct sproto_timings times;
};

// Records a target's step as finished now: in its steps, which the delivered post lists, and, where
// it took time of ours, in the times "usual" is read from.
static void pr_finish(const struct sproto_note *n, struct sproto_target *t, str stage, bool timed, int64_t now,
                      struct pr_gathered *g) {
    int64_t took = 0;
    if (timed && now > t->since) {
        took = now - t->since;
        struct sproto_timing *x = DECL_PUSH(g->times, alloc_heap());
        x->repo = pr_buf_of(buf_str(&t->repo));
        x->name = pr_buf_of(stage);
        buf_init(&x->source, alloc_heap());
        sproto_note_key(n, &x->source);
        buf_put_byte(&x->source, ' ');
        buf_put(&x->source, buf_str(&t->tag));
        x->seconds = took;
        x->at = now;
    }
    struct sproto_step_done *step = DECL_PUSH(t->steps, alloc_heap());
    step->stage = pr_buf_of(stage);
    step->at = now;
    step->took = took;
    t->since = now;
}

// Keeps problem, where there is one, with t's facts under it.
static void pr_problem(struct pr_gathered *g, const struct buf *problem, const struct sproto_target *t) {
    if (problem->len == 0) {
        return;
    }
    struct buf *p = DECL_PUSH(g->problems, alloc_heap());
    buf_init(p, alloc_heap());
    pr_with_facts(buf_str(problem), t, p);
}

// t's release step, where it hasn't released: stage is the step the target in d was on.
STATUS static enum status pr_look_release(const struct pr_look *l, const struct sproto_note *n,
                                          struct sproto_target *t, str stage, int64_t now, struct pr_gathered *g,
                                          struct pr_error *err) {
    struct pr_repo_topics e = {0};
    bool listed = false;
    if (pr_look_suites(l, buf_str(&t->repo), &e, &listed, err) != status_ok) {
        pr_repo_topics_drop(&e);
        return status_failed;
    }
    pr_buf_set(&t->job, listed ? pr_delivery_job(&e) : STR(""));
    pr_repo_topics_drop(&e);
    t->delivers = t->job.len > 0;
    // A downstream repo on the suites takes the module up by anvil's bump on its main (MQ-8), which
    // its step's words say; set on each look, so a target kept before the field says it too.
    t->queue_bumps = listed && t->needs.len > 0;
    struct buf problem;
    buf_init(&problem, alloc_heap());
    enum status s = pr_look_for_release(l, n, t, now, &problem, err);
    if (s == status_ok) {
        pr_problem(g, &problem, t);
    }
    if (s == status_ok && t->released) {
        // A downstream repo off the suites that already carried it took no time of ours. One on the
        // suites waits for anvil's bump, which comes after the release that listed it, so its wait
        // to a release is the step's; settled on the look that listed it, it took none. A run that
        // released nothing, or a take-up nothing released, gives no release time.
        bool timed = (t->needs.len == 0 || t->started > 0 || (listed && t->tag.len > 0)) && t->unreleased.len == 0;
        pr_finish(n, t, stage, timed, now, g);
    }
    buf_drop(&problem);
    return s;
}

// t's install step: on this PC and, where its run delivers it, on every home PC it goes to.
// unread is why what this PC installed couldn't be read, nullptr when it was.
STATUS static enum status pr_look_install(const struct pr_look *l, const struct sproto_note *n,
                                          struct sproto_target *t, const struct pr_installs *installed,
                                          const struct pr_error *unread, int64_t now, struct pr_gathered *g,
                                          struct pr_error *err) {
    // A release its run delivers to the PCs is waited for on them whether or not this PC has the
    // app yet: a first release, or one this PC never installed, isn't delivered by publishing it
    // (AGT-84).
    const struct pr_install *found = pr_installed_of(installed, buf_str(&t->repo));
    if ((found == nullptr && !t->delivers && unread == nullptr) || t->tag.len == 0) {
        t->done = true;
        return status_ok;
    }
    pr_buf_set(&t->tool, found != nullptr ? buf_str(&found->tool) : STR(""));
    if (t->tool.len == 0) {
        pr_tool_of(l, buf_str(&t->repo), buf_str(&t->tag), &t->tool);
    }
    // Whether this PC has the app isn't known, so a release nothing delivers to the PCs waits at
    // this step until it is; the steps before it went on (ORD-1091, hub's ruling (a)).
    if (unread != nullptr && !t->delivers) {
        return status_ok;
    }
    bool done = found != nullptr && pr_at_least(buf_str(&found->tag), buf_str(&t->tag));
    if (l->pc_reports != nullptr || t->delivers) {
        struct buf problem;
        buf_init(&problem, alloc_heap());
        enum status s = pr_on_pcs(l, n, t, &done, &problem, err);
        if (s == status_ok) {
            pr_problem(g, &problem, t);
        }
        buf_drop(&problem);
        if (s != status_ok) {
            return s;
        }
    }
    if (done) {
        pr_finish(n, t, STR(SPROTO_STAGE_INSTALL), true, now, g);
        t->done = true;
    }
    return status_ok;
}

// Moves more's targets onto the end of d's.
static void pr_targets_append(struct sproto_delivery *d, struct sproto_delivery *more) {
    for (size_t i = 0; i < more->targets.len; i++) {
        *DECL_PUSH(d->targets, alloc_heap()) = more->targets.items[i];
        more->targets.items[i] = (struct sproto_target){0};
    }
    decl_drop(&sproto_delivery_decl, more);
}

// One look at the target at i of d, a copy of it in t.
STATUS static enum status pr_look_target(const struct pr_look *l, const struct sproto_note *n,
                                         struct sproto_delivery *d, size_t i, struct sproto_target *t,
                                         const struct pr_installs *installed, const struct pr_error *unread,
                                         int64_t now, struct pr_gathered *g, struct pr_error *err) {
    enum status s = status_ok;
    if (!t->released) {
        struct buf doing;
        buf_init(&doing, alloc_heap());
        struct buf stage;
        buf_init(&stage, alloc_heap());
        sproto_target_step(&d->targets.items[i], &doing, &stage);
        s = pr_look_release(l, n, t, buf_str(&stage), now, g, err);
        buf_drop(&stage);
        buf_drop(&doing);
    }
    if (s == status_ok && t->released && !t->followed) {
        struct sproto_delivery more = {0};
        s = pr_downstream(l, t, d->targets.items, d->targets.len, now, &more, err);
        if (s == status_ok) {
            pr_targets_append(d, &more);
            t->followed = true;
        }
        decl_drop(&sproto_delivery_decl, &more);
    }
    struct buf problem;
    buf_init(&problem, alloc_heap());
    if (s == status_ok && t->released && t->followed && !t->deployed) {
        s = pr_deployed(l, n, t, &problem, err);
        if (s == status_ok) {
            pr_problem(g, &problem, t);
            if (t->deployed && t->apps.len > 0) {
                pr_finish(n, t, STR(SPROTO_STAGE_CLUSTER), true, now, g);
            }
        }
    }
    buf_clear(&problem);
    if (s == status_ok && t->released && t->followed && t->deployed && !t->applied) {
        s = pr_on_applier(l, n, t, &problem, err);
        if (s == status_ok) {
            pr_problem(g, &problem, t);
            if (t->applied && t->applier.len > 0) {
                pr_finish(n, t, STR(SPROTO_STAGE_APPLY), true, now, g);
            }
        }
    }
    buf_drop(&problem);
    if (s == status_ok && t->released && t->followed && t->deployed && t->applied) {
        s = pr_look_install(l, n, t, installed, unread, now, g, err);
    }
    return s;
}

// Takes the target at i out of d.
static void pr_targets_remove(struct sproto_delivery *d, size_t i) {
    decl_drop(&sproto_target_decl, &d->targets.items[i]);
    for (size_t k = i + 1; k < d->targets.len; k++) {
        d->targets.items[k - 1] = d->targets.items[k];
    }
    d->targets.len--;
}

// Each unfinished target's lateness, and whether every target is done.
static void pr_late(const struct pr_look *l, struct sproto_delivery *d, int64_t now) {
    d->done = true;
    for (size_t i = 0; i < d->targets.len; i++) {
        struct sproto_target *t = &d->targets.items[i];
        t->late = 0;
        if (t->done) {
            continue;
        }
        d->done = false;
        struct buf doing;
        buf_init(&doing, alloc_heap());
        struct buf stage;
        buf_init(&stage, alloc_heap());
        sproto_target_step(t, &doing, &stage);
        // A late step is the strip's to show, never a wake (AGT-83). Late keeps the limit it passed,
        // not the time so far, so a step that stays late changes nothing on later looks (AHT-71).
        int64_t limit = pr_late_after(l->usual(l->context, buf_str(&t->repo), buf_str(&stage)));
        if (now - t->since > limit) {
            t->late = limit;
        }
        buf_drop(&stage);
        buf_drop(&doing);
    }
}

// d's first target, the PR's own, where it has none yet.
static void pr_first_target(const struct sproto_note *n, struct sproto_delivery *d) {
    if (d->targets.len > 0) {
        return;
    }
    struct sproto_target *t = DECL_PUSH(d->targets, alloc_heap());
    pr_record_copy(&sproto_target_decl, &(struct sproto_target){0}, t);
    pr_buf_set(&t->repo, buf_str(&n->repo));
    t->since = n->merged > 1 ? n->merged : 1;
}

enum status pr_advance(const struct pr_look *l, const struct sproto_note *n, struct sproto_delivery *d,
                       struct buf *problem, struct sproto_timings *times, struct pr_error *err) {
    int64_t now = l->now(l->context);
    pr_first_target(n, d);
    // What this PC installed is read once a look. Unread, the look goes on, and only a target at
    // its install step waits on it (ORD-1091).
    struct pr_installs installed = {0};
    struct pr_error why_unread;
    const struct pr_error *unread = nullptr;
    if (l->installed != nullptr && l->installed(l->context, &installed, &why_unread) != status_ok) {
        pr_installs_drop(&installed);
        installed = (struct pr_installs){0};
        unread = &why_unread;
    }
    struct pr_gathered g = {0};
    enum status s = status_ok;
    size_t i = 0;
    while (s == status_ok && i < d->targets.len) {
        if (d->targets.items[i].done) {
            i++;
            continue;
        }
        bool none = false;
        s = pr_no_take_up(l, n, d->targets.items, d->targets.len, &d->targets.items[i], &none, err);
        if (s == status_ok && none) {
            pr_targets_remove(d, i);
            continue;
        }
        struct sproto_target t = {0};
        if (s == status_ok) {
            pr_record_copy(&sproto_target_decl, &d->targets.items[i], &t);
            s = pr_look_target(l, n, d, i, &t, &installed, unread, now, &g, err);
        }
        if (s == status_ok) {
            decl_drop(&sproto_target_decl, &d->targets.items[i]);
            d->targets.items[i] = t;
            i++;
        } else {
            decl_drop(&sproto_target_decl, &t);
        }
    }
    pr_installs_drop(&installed);
    if (s == status_ok) {
        pr_late(l, d, now);
        if (d->done) {
            pr_ticket(l, n, &d->ticket);
        } else {
            // Each problem is a post of its own.
            for (size_t k = 0; k < g.problems.len; k++) {
                if (k > 0) {
                    buf_put(problem, STR("\n\n"));
                }
                buf_put(problem, buf_str(&g.problems.items[k]));
            }
        }
        for (size_t k = 0; k < g.times.len; k++) {
            *DECL_PUSH(*times, alloc_heap()) = g.times.items[k];
            g.times.items[k] = (struct sproto_timing){0};
        }
    }
    sproto_timings_drop(&g.times);
    forgejo_list_drop(&decl_string, &g.problems);
    return s;
}
