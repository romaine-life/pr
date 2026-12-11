// An app's release is delivered to every home PC its manifest targets, not only this one (pcs.go,
// pcwords.go): the release's delivery job runs the PC's installer on each (at-update), and each
// PC's installer says on the activity topic what it installed, or why it couldn't (AHT-231). So the
// install step waits for every targeted PC's word, read from the topic or the delivery job's lines
// for it, and the delivered post lists each one's result (AGT-67). A PC checked out
// (pipeline-templates' home-sync/checked-out.json) takes it on its next catch-up, so it isn't
// waited for. A landing's batch (MQ-11) delivers a release whose own run skipped its deliver job.
#include "internal.h"

// Where the home PCs are listed, and which of them an app's release goes to.
#define PR_HOME_REPO "romaine-life/shell-config-profile-home"
#define PR_HOME_STATE "machine/state.json"
#define PR_CHECKED_OUT "home-sync/checked-out.json"
// Without a manifest, installed only on a PC that runs a Forgejo runner.
#define PR_RUNNER_TOOL "forgejo-runner"
// A failure from before the release, for clocks that disagree.
#define PR_INSTALLED_SKEW 60
// The start of an attempt not begun: every failure heard so far is of an earlier attempt.
#define PR_NOT_BEGUN INT64_MAX

// shell-config-profile-home's machine list: each PC, and its forgejoRunner entry as Go's
// json.RawMessage keeps it (empty where the key never came).
#define PR_MACHINE(X) X(raw, runner, "forgejoRunner", .flags = DECL_DEFAULT)
DECL_RECORD(pr_machine, PR_MACHINE);
DECL_DESCRIBE(pr_machine, PR_MACHINE, .null_empty = true);
#define PR_HOME_STATE_FIELDS(X) X(opt(map(record(pr_machine))), machines, "machines")
DECL_RECORD(pr_home_state, PR_HOME_STATE_FIELDS);
DECL_DESCRIBE(pr_home_state, PR_HOME_STATE_FIELDS, .null_empty = true);

// An app's manifest as pcs.go reads it: each app's targets.
#define PR_APP_TARGETS(X) X(list(string), targets, "targets", .flags = DECL_DEFAULT)
DECL_RECORD(pr_app_targets, PR_APP_TARGETS);
DECL_DESCRIBE(pr_app_targets, PR_APP_TARGETS, .null_empty = true);
#define PR_MANIFEST(X) X(opt(map(record(pr_app_targets))), apps, "apps")
DECL_RECORD(pr_manifest, PR_MANIFEST);
DECL_DESCRIBE(pr_manifest, PR_MANIFEST, .null_empty = true);
// The same, its apps only named (pcwords.go's appsOnly).
#define PR_APPS_ONLY(X) X(opt(map(raw)), apps, "apps")
DECL_RECORD(pr_apps_only, PR_APPS_ONLY);
DECL_DESCRIBE(pr_apps_only, PR_APPS_ONLY, .null_empty = true);

// The manifest files an app's installer reads, in its order (pipeline-templates suites/input-patterns.mjs
// appManifests): package.toml, else at-app.toml from before at-update became package-tool (SES-633,
// ORD-952), else at-app.json for a release that has only that (AU-12, SO-15).
static const char *const pr_manifest_files[] = {"package.toml", "at-app.toml", "at-app.json"};

// repo's manifest at tag into data, and *file the one it is; *file nullptr where it has neither.
// A failure names the file it was reading.
STATUS static enum status pr_manifest_at(const struct pr_look *l, str repo, str tag, const char **file,
                                         struct buf *data, struct pr_error *err) {
    *file = nullptr;
    for (size_t i = 0; i < sizeof pr_manifest_files / sizeof pr_manifest_files[0]; i++) {
        struct forgejo_error ferr;
        buf_clear(data);
        if (forgejo_file(l->forge, repo, tag, str_from(pr_manifest_files[i]), data, &ferr) == status_ok) {
            *file = pr_manifest_files[i];
            return status_ok;
        }
        pr_fail_forgejo(err, &ferr);
        if (!pr_not_found(err)) {
            pr_wrap(err, "%s: ", pr_manifest_files[i]);
            return status_failed;
        }
    }
    buf_clear(data);
    return status_ok;
}

// A manifest file's text read into a record of type t, as at-update reads it: a .toml one's tables as
// the at-app crate parses them, at-app.json as written; either without a byte order mark. why
// gets the failure.
static bool pr_manifest_read(const char *file, str data, const struct decl_type *t, void *value, struct buf *why) {
    str rest;
    if (pr_strip_prefix(data, STR("\xEF\xBB\xBF"), &rest)) {
        data = rest;
    }
    struct error e;
    enum status s = str_ends_with(str_from(file), STR(".json")) ? decl_json_read(t, data, value, alloc_heap(), &e)
                                                                : decl_toml_read(t, data, value, alloc_heap(), &e);
    if (s != status_ok) {
        str text = error_text(&e);
        buf_format(why, "%s: %.*s", file, (int)text.len, text.ptr);
        return false;
    }
    return true;
}

// The PCs tool's manifest at tag in repo names, as at-update reads them, appended to targets: "*"
// where it names none, or where the release has no manifest to say, which *manifest reports.
STATUS static enum status pr_targets(const struct pr_look *l, str repo, str tag, str tool,
                                     struct forgejo_strings *targets, bool *manifest, struct pr_error *err) {
    const char *file = nullptr;
    struct buf data;
    buf_init(&data, alloc_heap());
    *manifest = false;
    if (pr_manifest_at(l, repo, tag, &file, &data, err) != status_ok) {
        pr_wrap(err, "which PCs %.*s %.*s goes to: ", (int)repo.len, repo.ptr, (int)tag.len, tag.ptr);
        buf_drop(&data);
        return status_failed;
    }
    bool named = false;
    if (file != nullptr) {
        *manifest = true;
        struct pr_manifest m = {0};
        struct buf why;
        buf_init(&why, alloc_heap());
        if (!pr_manifest_read(file, buf_str(&data), &pr_manifest_decl, &m, &why)) {
            // at-update can't read it either, so each PC refuses the release and says why: every
            // PC is waited for (AGT-84).
            struct logline_field fields[] = {{STR("repo"), repo}, {STR("tag"), tag}, {STR("err"), buf_str(&why)}};
            pr_warn(STR("release manifest unreadable"), fields, 3);
        } else {
            for (size_t i = 0; m.apps.some && i < m.apps.value.len; i++) {
                const struct pr_app_targets *app = &m.apps.value.items[i].value;
                if (str_eq(buf_str(&m.apps.value.items[i].key), tool) && app->targets.len > 0) {
                    for (size_t k = 0; k < app->targets.len; k++) {
                        *DECL_PUSH(*targets, alloc_heap()) = pr_buf_of(buf_str(&app->targets.items[k]));
                    }
                    named = true;
                }
            }
        }
        buf_drop(&why);
        decl_drop(&pr_manifest_decl, &m);
    }
    if (!named) {
        *DECL_PUSH(*targets, alloc_heap()) = pr_buf_of(STR("*"));
    }
    buf_drop(&data);
    return status_ok;
}

static void pr_sort_strings(struct forgejo_strings *l) {
    for (size_t i = 1; i < l->len; i++) {
        for (size_t k = i; k > 0 && str_compare(buf_str(&l->items[k - 1]), buf_str(&l->items[k])) > 0; k--) {
            struct buf t = l->items[k];
            l->items[k] = l->items[k - 1];
            l->items[k - 1] = t;
        }
    }
}

enum status pr_look_pcs(const struct pr_look *l, str repo, str tag, str tool, struct forgejo_strings *pcs,
                        struct forgejo_strings *away, struct pr_error *err) {
    struct forgejo_strings targets = {0};
    bool manifest = false;
    if (pr_targets(l, repo, tag, tool, &targets, &manifest, err) != status_ok) {
        forgejo_list_drop(&decl_string, &targets);
        return status_failed;
    }
    struct buf data;
    buf_init(&data, alloc_heap());
    struct forgejo_error ferr;
    struct pr_home_state state = {0};
    struct error e;
    enum status s = status_ok;
    if (forgejo_file(l->forge, STR(PR_HOME_REPO), STR("main"), STR(PR_HOME_STATE), &data, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        pr_wrap(err, "the home PCs (%s %s): ", PR_HOME_REPO, PR_HOME_STATE);
        s = status_failed;
    } else if (decl_json_read(&pr_home_state_decl, buf_str(&data), &state, alloc_heap(), &e) != status_ok) {
        str why = error_text(&e);
        pr_fail(err, pr_other, "%s: %.*s", PR_HOME_STATE, (int)why.len, why.ptr);
        s = status_failed;
    }
    for (size_t i = 0; s == status_ok && state.machines.some && i < state.machines.value.len; i++) {
        str name = buf_str(&state.machines.value.items[i].key);
        str runner = buf_str(&state.machines.value.items[i].value.runner);
        // Go's RawMessage: empty where the key never came, its text where it did.
        bool absent = runner.len == 0 || str_eq(runner, STR("null"));
        if (!manifest && str_eq(tool, STR(PR_RUNNER_TOOL)) && absent) {
            continue;
        }
        for (size_t k = 0; k < targets.len; k++) {
            str want = buf_str(&targets.items[k]);
            if (str_eq(want, STR("*")) || pr_equal_fold(want, name)) {
                *DECL_PUSH(*pcs, alloc_heap()) = pr_buf_of(name);
                break;
            }
        }
    }
    pr_sort_strings(pcs);
    decl_drop(&pr_home_state_decl, &state);
    if (s == status_ok) {
        buf_clear(&data);
        if (forgejo_file(l->forge, STR(PR_SUITES_REPO), STR("main"), STR(PR_CHECKED_OUT), &data, &ferr) != status_ok) {
            pr_fail_forgejo(err, &ferr);
            s = pr_not_found(err) ? status_ok : status_failed;
        } else if (decl_json_read_list(&decl_string, buf_str(&data), away, alloc_heap(), &e) != status_ok) {
            str why = error_text(&e);
            pr_fail(err, pr_other, "%s: %.*s", PR_CHECKED_OUT, (int)why.len, why.ptr);
            s = status_failed;
        }
    }
    buf_drop(&data);
    forgejo_list_drop(&decl_string, &targets);
    return s;
}

void pr_tool_of(const struct pr_look *l, str repo, str tag, struct buf *out) {
    str name = pr_path_base(repo);
    const char *file = nullptr;
    struct buf data;
    buf_init(&data, alloc_heap());
    struct pr_error err;
    struct pr_apps_only m = {0};
    struct buf why;
    buf_init(&why, alloc_heap());
    str only = name;
    if (pr_manifest_at(l, repo, tag, &file, &data, &err) == status_ok && file != nullptr &&
        pr_manifest_read(file, buf_str(&data), &pr_apps_only_decl, &m, &why) && m.apps.some &&
        m.apps.value.len == 1 && !str_eq(buf_str(&m.apps.value.items[0].key), name)) {
        only = buf_str(&m.apps.value.items[0].key);
    }
    buf_put(out, only);
    buf_drop(&why);
    decl_drop(&pr_apps_only_decl, &m);
    buf_drop(&data);
}

// --- Each PC's word (pcwords.go) -------------------------------------------------------------------

// The run that delivers a release to the PCs: its repo and number, its delivery job, whether that job
// has ended and passed, and since, when the job's latest attempt began. For a release a landing's
// batch delivers, batch is the landing, and held says the batch has no run to read yet.
struct pr_delivery_run {
    bool some;
    str repo;
    int64_t number;
    struct forgejo_job job;
    bool ended;
    bool passed;
    int64_t since;
    struct buf batch;
    bool held;
};

static void pr_delivery_run_drop(struct pr_delivery_run *r) {
    decl_drop(&forgejo_job_decl, &r->job);
    buf_drop(&r->batch);
    *r = (struct pr_delivery_run){0};
}

// The job among a run's that delivers the release, by the name the target's topics give it (the
// release suite's deliver); a skipped job of the name ran nothing (SES-318). nullptr for none.
static const struct forgejo_job *pr_delivery_job_of(str job, const struct forgejo_job_list *jobs) {
    str name = job.len == 0 ? STR(SPROTO_JOB_DELIVER) : job;
    struct buf suffix;
    buf_init(&suffix, alloc_heap());
    buf_put(&suffix, STR(" / "));
    buf_put(&suffix, name);
    const struct forgejo_job *found = nullptr;
    for (size_t i = 0; i < jobs->len && found == nullptr; i++) {
        const struct forgejo_job *j = &jobs->items[i];
        str n = buf_str(&j->name);
        if (!str_eq(buf_str(&j->status), STR("skipped")) && (str_eq(n, name) || str_ends_with(n, buf_str(&suffix)))) {
            found = j;
        }
    }
    buf_drop(&suffix);
    return found;
}

static bool pr_job_ended(str status) {
    return str_eq(status, STR("success")) || str_eq(status, STR("failure")) || str_eq(status, STR("cancelled"));
}

// When job's latest attempt began, as its first step's start; PR_NOT_BEGUN for a job yet to run or
// with no step started. An ended job with no step known is taken as begun before anything was
// heard.
STATUS static enum status pr_attempt_start(const struct pr_look *l, str repo, const struct forgejo_job *job, bool over,
                                           int64_t *since, struct pr_error *err) {
    str status = buf_str(&job->status);
    *since = PR_NOT_BEGUN;
    if (str_eq(status, STR("waiting")) || str_eq(status, STR("blocked"))) {
        return status_ok;
    }
    struct forgejo_job full = {0};
    struct forgejo_error ferr;
    if (forgejo_job(l->forge, repo, job->id, &full, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        decl_drop(&forgejo_job_decl, &full);
        return status_failed;
    }
    int64_t first = 0;
    for (size_t i = 0; i < full.steps.len; i++) {
        bool ok = false;
        int64_t at = pr_forgejo_time(buf_str(&full.steps.items[i].started), &ok);
        int64_t secs = at / 1000000000;
        if (ok && (first == 0 || secs < first)) {
            first = secs;
        }
    }
    decl_drop(&forgejo_job_decl, &full);
    if (first != 0 || over) {
        *since = first;
    }
    return status_ok;
}

// Fills r from a delivery job found in repo's run number.
STATUS static enum status pr_found_delivery(const struct pr_look *l, str repo, int64_t number,
                                            const struct forgejo_job *job, struct pr_delivery_run *r,
                                            struct pr_error *err) {
    r->some = true;
    r->repo = repo;
    r->number = number;
    pr_record_copy(&forgejo_job_decl, job, &r->job);
    r->ended = pr_job_ended(buf_str(&job->status));
    r->passed = str_eq(buf_str(&job->status), STR("success"));
    return pr_attempt_start(l, repo, job, r->ended, &r->since, err);
}

// The run of the landing's batch that delivers a release whose own run skipped its deliver job, as
// its anvil delivery status says.
STATUS static enum status pr_batch_delivery(const struct pr_look *l, const struct forgejo_status *s,
                                            struct pr_delivery_run *r, struct pr_error *err) {
    bool pending = str_eq(buf_str(&s->status), STR("pending"));
    int64_t number = pr_batch_run(s);
    if (number == 0 && !pending) {
        return status_ok;
    }
    r->some = true;
    r->held = true;
    r->repo = STR(PR_SUITES_REPO);
    r->batch = pr_buf_of(pr_landing(s));
    if (number == 0) {
        return status_ok;
    }
    r->number = number;
    struct forgejo_run run = {0};
    struct forgejo_job_list jobs = {0};
    struct forgejo_error ferr;
    enum status st = forgejo_run(l->forge, r->repo, number, &run, &ferr);
    if (st == status_ok && run.id != 0) {
        st = forgejo_jobs(l->forge, r->repo, run.id, &jobs, &ferr);
    }
    if (st != status_ok) {
        pr_fail_forgejo(err, &ferr);
    }
    const struct forgejo_job *found = st == status_ok ? pr_delivery_job_of(STR(SPROTO_JOB_DELIVER), &jobs) : nullptr;
    if (st == status_ok && found != nullptr) {
        r->held = false;
        st = pr_found_delivery(l, r->repo, number, found, r, err);
    } else if (st == status_ok && !pending) {
        r->held = false;
        r->job.name = pr_buf_of(STR(SPROTO_JOB_DELIVER));
        r->job.status = pr_buf_of(buf_str(&s->status));
        r->ended = true;
        r->passed = str_eq(buf_str(&s->status), STR("success"));
        r->since = 0;
    }
    forgejo_list_drop(&forgejo_job_decl, &jobs);
    decl_drop(&forgejo_run_decl, &run);
    return st;
}

// The release run of t's release: the newest run on the commit its tag names whose delivery job ran
// or is to run, none (r->some false) while there is none (AGT-81).
STATUS static enum status pr_delivery_run_of(const struct pr_look *l, const struct sproto_target *t,
                                             struct pr_delivery_run *r, struct pr_error *err) {
    str repo = buf_str(&t->repo);
    struct forgejo_tag_list tags = {0};
    struct forgejo_status_list statuses = {0};
    struct forgejo_run_list runs = {0};
    struct forgejo_error ferr;
    enum status s = forgejo_tags(l->forge, repo, &tags, &ferr);
    if (s != status_ok) {
        pr_fail_forgejo(err, &ferr);
    }
    str sha = STR("");
    for (size_t i = 0; s == status_ok && i < tags.len; i++) {
        if (str_eq(buf_str(&tags.items[i].name), buf_str(&t->tag))) {
            sha = buf_str(&tags.items[i].commit.sha);
        }
    }
    if (s != status_ok || sha.len == 0) {
        forgejo_list_drop(&forgejo_tag_decl, &tags);
        return s;
    }
    if (forgejo_statuses(l->forge, repo, sha, &statuses, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        s = status_failed;
    } else {
        s = pr_look_commit_runs(l, repo, sha, &statuses, &runs, err);
    }
    bool found = false;
    for (size_t i = 0; s == status_ok && i < runs.len && !found; i++) {
        const struct forgejo_run *run = &runs.items[i];
        if (run->id == 0) {
            continue;
        }
        struct forgejo_job_list jobs = {0};
        if (forgejo_jobs(l->forge, repo, run->id, &jobs, &ferr) != status_ok) {
            pr_fail_forgejo(err, &ferr);
            s = status_failed;
        }
        const struct forgejo_job *job = s == status_ok ? pr_delivery_job_of(buf_str(&t->job), &jobs) : nullptr;
        if (job != nullptr && !(str_eq(buf_str(&job->status), STR("cancelled")) && job->task_id == 0)) {
            found = true;
            s = pr_found_delivery(l, repo, run->index, job, r, err);
        }
        forgejo_list_drop(&forgejo_job_decl, &jobs);
    }
    if (s == status_ok && !found) {
        const struct forgejo_status *batch = pr_batch_status(&statuses);
        if (batch != nullptr) {
            s = pr_batch_delivery(l, batch, r, err);
        }
    }
    forgejo_list_drop(&forgejo_run_decl, &runs);
    forgejo_list_drop(&forgejo_status_decl, &statuses);
    forgejo_list_drop(&forgejo_tag_decl, &tags);
    return s;
}

// What the session hears of PCs that didn't take t's release: each with why, and the run whose
// delivery job said so; appended.
static void pr_install_failed(const struct sproto_note *n, const struct sproto_target *t,
                              const struct pr_delivery_run *run, struct buf *out) {
    struct sproto_notice x;
    sproto_notice_new(&x, alloc_heap(), STR("Install failed"), buf_str(&n->title), buf_str(&n->url));
    struct buf v;
    buf_init(&v, alloc_heap());
    buf_put(&v, pr_path_base(buf_str(&t->repo)));
    buf_put_byte(&v, ' ');
    sproto_link(buf_str(&t->tag), buf_str(&t->release_url), &v);
    sproto_notice_row(&x, STR("release"), buf_str(&v));
    for (size_t i = 0; i < t->pcs.len; i++) {
        const struct sproto_pc_result *r = &t->pcs.items[i];
        if (r->failed.len > 0 && !r->away) {
            str failed = pr_trim(buf_str(&r->failed));
            str why = failed;
            str rest;
            pr_cut(failed, STR("\n"), &why, &rest);
            sproto_notice_text(&x, buf_str(&r->name), why);
        }
    }
    struct buf page;
    buf_init(&page, alloc_heap());
    struct buf again;
    buf_init(&again, alloc_heap());
    buf_put(&again, STR("for a fault outside the release, such as a PC that was off"));
    str job = run->some ? buf_str(&run->job.name) : STR("");
    if (run->some) {
        pr_run_page(run->repo, run->number, &page);
        struct buf name;
        buf_init(&name, alloc_heap());
        buf_clear(&v);
        buf_format(&v, "run %lld", (long long)run->number);
        sproto_link(buf_str(&v), buf_str(&page), &name);
        buf_format(&name, ", job %.*s", (int)job.len, job.ptr);
        buf_clear(&v);
        if (run->batch.len > 0) {
            str suites = pr_path_base(STR(PR_SUITES_REPO));
            buf_format(&v, "%.*s %.*s, %.*s's batch", (int)suites.len, suites.ptr, (int)name.len, name.ptr,
                       (int)run->batch.len, run->batch.ptr);
            buf_put(&again, STR("; it asks each PC for every release of the batch again"));
        } else {
            buf_put(&v, buf_str(&name));
        }
        sproto_notice_row(&x, STR("run"), buf_str(&v));
        buf_drop(&name);
    }
    buf_clear(&v);
    sproto_code(buf_str(&t->tool), &v);
    buf_format(&v, " %.*s or later on each PC above", (int)t->tag.len, t->tag.ptr);
    sproto_notice_row(&x, STR("waiting for"), buf_str(&v));
    if (run->some && page.len > 0) {
        struct buf cmd;
        buf_init(&cmd, alloc_heap());
        buf_format(&cmd, "pull-request logs %.*s --job %.*s", (int)page.len, page.ptr, (int)job.len, job.ptr);
        buf_clear(&v);
        sproto_code(buf_str(&cmd), &v);
        sproto_notice_claude(&x, STR("log"), buf_str(&v));
        buf_clear(&cmd);
        buf_format(&cmd, "pull-request rerun %.*s --job %.*s", (int)page.len, page.ptr, (int)job.len, job.ptr);
        buf_clear(&v);
        sproto_code(buf_str(&cmd), &v);
        buf_format(&v, ", %.*s", (int)again.len, again.ptr);
        sproto_notice_claude(&x, STR("rerun"), buf_str(&v));
        buf_drop(&cmd);
    }
    sproto_notice_claude(&x, STR("fix"), STR("a new PR, for a fault in the release, such as its manifest"));
    sproto_notice_write(&x, out);
    sproto_notice_drop(&x);
    buf_drop(&again);
    buf_drop(&page);
    buf_drop(&v);
}

// Sets a PC's result to only its name and the release it took (Go's PCResult{Name, Version}).
static void pr_pc_took(struct sproto_pc_result *r, str version, int64_t at) {
    pr_buf_set(&r->version, version);
    pr_buf_set(&r->failed, STR(""));
    pr_buf_set(&r->runs, STR(""));
    r->away = false;
    r->at = at;
}

static bool pr_strings_have(const struct forgejo_strings *l, str s) {
    for (size_t i = 0; i < l->len; i++) {
        if (str_eq(buf_str(&l->items[i]), s)) {
            return true;
        }
    }
    return false;
}

// What a PC's lines in the delivery run say of r, a PC still without tag; runs and delivery name
// what ran at-update there, as a failure names it.
static void pr_pc_word_read(struct sproto_pc_result *r, const struct pr_pc_word *w, const struct pr_delivery_run *run,
                            str tag, str runs, str delivery, str installer) {
    str job_status = buf_str(&run->job.status);
    if (w->version.len > 0 && pr_at_least(buf_str(&w->version), tag)) {
        pr_pc_took(r, buf_str(&w->version), 0);
        return;
    }
    if (w->answered && w->refused.len == 0 && pr_at_least(buf_str(&w->answer_tag), tag)) {
        // Its at-update's answer for this release, in a request naming several.
        pr_pc_took(r, buf_str(&w->answer_tag), 0);
        return;
    }
    if (!run->ended) {
        return; // its run there is still going, or yet to start
    }
    if (w->away) {
        r->away = true;
        pr_buf_set(&r->failed, STR(""));
        return;
    }
    if (w->refused.len > 0) {
        // This release's own failure there, not another's that failed the PC's run.
        pr_buf_set(&r->failed, buf_str(&w->refused));
        return;
    }
    if (w->failed.len > 0) {
        pr_buf_set(&r->failed, buf_str(&w->failed));
        return;
    }
    if (r->away && w->lines == 0) {
        return; // checked out and not reached: it takes the release at its next run
    }
    if (w->up_to_date || run->passed || (str_eq(job_status, STR("failure")) && w->lines > 0)) {
        // at-update ran there to the end (AGT-81).
        pr_pc_took(r, tag, 0);
        return;
    }
    if (r->failed.len > 0) {
        return;
    }
    pr_buf_set(&r->failed, STR(""));
    if (str_eq(job_status, STR("cancelled"))) {
        buf_format(&r->failed, "%.*s was cancelled before this PC's %.*s answered", (int)delivery.len, delivery.ptr,
                   (int)installer.len, installer.ptr);
    } else {
        buf_format(&r->failed, "%.*s %.*s failed without saying why on this PC", (int)runs.len, runs.ptr,
                   (int)installer.len, installer.ptr);
    }
}

// Reads what the delivery run's log says of each PC still without the release (AGT-81).
static void pr_read_run_words(const struct pr_look *l, struct sproto_target *t, const struct forgejo_strings *pcs,
                              const struct pr_delivery_run *run) {
    for (size_t i = 0; i < t->pcs.len; i++) {
        struct sproto_pc_result *r = &t->pcs.items[i];
        if (r->version.len == 0 && r->failed.len > 0 && r->at < run->since) {
            // A failure from before the delivery's latest attempt began is of an earlier one (AGT-89).
            pr_buf_set(&r->failed, STR(""));
            r->at = 0;
        }
    }
    struct buf log;
    buf_init(&log, alloc_heap());
    struct forgejo_error ferr;
    if (forgejo_job_log(l->forge, run->repo, run->job.id, 0, &log, &ferr) != status_ok) {
        buf_clear(&log);
    }
    struct pr_pc_word *words = ALLOC_ZEROED(alloc_heap(), struct pr_pc_word, pcs->len + 1);
    pr_delivery_words(buf_str(&log), pcs->items, pcs->len, buf_str(&t->tool), buf_str(&t->repo), words);
    // What ran at-update on the PCs, as a PC's failure names it.
    struct buf runs;
    buf_init(&runs, alloc_heap());
    struct buf delivery;
    buf_init(&delivery, alloc_heap());
    if (run->batch.len == 0) {
        buf_put(&runs, STR("the release run's"));
        buf_put(&delivery, STR("the release run's delivery"));
    } else {
        buf_format(&runs, "%.*s's batch run's", (int)run->batch.len, run->batch.ptr);
        buf_format(&delivery, "%.*s's batch delivery", (int)run->batch.len, run->batch.ptr);
    }
    str installer = sproto_target_installer(t);
    str tag = buf_str(&t->tag);
    for (size_t i = 0; i < t->pcs.len; i++) {
        struct sproto_pc_result *r = &t->pcs.items[i];
        if (r->version.len > 0) {
            continue;
        }
        const struct pr_pc_word *w = nullptr;
        for (size_t k = 0; k < pcs->len && w == nullptr; k++) {
            if (str_eq(buf_str(&pcs->items[k]), buf_str(&r->name))) {
                w = &words[k];
            }
        }
        static const struct pr_pc_word none = {0};
        w = w == nullptr ? &none : w;
        pr_pc_word_read(r, w, run, tag, buf_str(&runs), buf_str(&delivery), installer);
    }
    buf_drop(&delivery);
    buf_drop(&runs);
    pr_pc_words_drop(words, pcs->len);
    ALLOC_DROP(alloc_heap(), words, pcs->len + 1);
    buf_drop(&log);
}

// t's pcs, one per PC, from the PCs' word on the topic since the merge.
static void pr_pcs_from_reports(struct sproto_target *t, const struct forgejo_strings *pcs,
                                const struct forgejo_strings *away, const struct pr_pc_reports *reports) {
    forgejo_list_drop(&sproto_pc_result_decl, &t->pcs);
    for (size_t i = 0; i < pcs->len; i++) {
        str pc = buf_str(&pcs->items[i]);
        struct sproto_pc_result *r = DECL_PUSH(t->pcs, alloc_heap());
        r->name = pr_buf_of(pc);
        buf_init(&r->version, alloc_heap());
        buf_init(&r->failed, alloc_heap());
        buf_init(&r->runs, alloc_heap());
        r->away = pr_strings_have(away, pc);
        for (size_t k = 0; reports != nullptr && k < reports->len; k++) {
            const struct pr_pc_report *rep = &reports->items[k];
            if (!str_eq(buf_str(&rep->pc), pc)) {
                continue;
            }
            str version = buf_str(&rep->version);
            if (version.len > 0 && pr_at_least(version, buf_str(&t->tag))) {
                pr_pc_took(r, version, rep->at);
            } else if (version.len > 0) {
                pr_buf_set(&r->runs, version);
            } else if (rep->at >= t->since - PR_INSTALLED_SKEW) {
                // A failure before the release was published is of an older one.
                pr_buf_set(&r->version, STR(""));
                pr_buf_set(&r->failed, buf_str(&rep->failed));
                r->at = rep->at;
            }
        }
    }
}

// A PC checked out is named with the release it runs, read from as far back as the topic keeps.
STATUS static enum status pr_pcs_running(const struct pr_look *l, struct sproto_target *t, struct pr_error *err) {
    bool unknown = false;
    for (size_t i = 0; i < t->pcs.len; i++) {
        unknown = unknown || (t->pcs.items[i].version.len == 0 && t->pcs.items[i].runs.len == 0);
    }
    if (l->pc_reports == nullptr || !unknown) {
        return status_ok;
    }
    struct pr_pc_reports all = {0};
    if (l->pc_reports(l->context, buf_str(&t->tool), 0, &all, err) != status_ok) {
        pr_pc_reports_drop(&all);
        return status_failed;
    }
    for (size_t i = 0; i < t->pcs.len; i++) {
        struct sproto_pc_result *r = &t->pcs.items[i];
        if (r->version.len > 0 || r->runs.len > 0) {
            continue;
        }
        for (size_t k = 0; k < all.len; k++) {
            // Oldest first, so the last is what it runs.
            if (str_eq(buf_str(&all.items[k].pc), buf_str(&r->name)) && all.items[k].version.len > 0) {
                pr_buf_set(&r->runs, buf_str(&all.items[k].version));
            }
        }
    }
    pr_pc_reports_drop(&all);
    return status_ok;
}

enum status pr_on_pcs(const struct pr_look *l, const struct sproto_note *n, struct sproto_target *t, bool *done,
                      struct buf *problem, struct pr_error *err) {
    *done = false;
    struct forgejo_strings pcs = {0};
    struct forgejo_strings away = {0};
    struct pr_pc_reports reports = {0};
    struct pr_delivery_run run = {0};
    enum status s = pr_look_pcs(l, buf_str(&t->repo), buf_str(&t->tag), buf_str(&t->tool), &pcs, &away, err);
    if (s == status_ok && l->pc_reports != nullptr) {
        // A release is made after its merge, so nothing before the merge installed it.
        s = l->pc_reports(l->context, buf_str(&t->tool), n->merged, &reports, err);
    }
    if (s == status_ok) {
        pr_pcs_from_reports(t, &pcs, &away, &reports);
        bool missing = false;
        for (size_t i = 0; i < t->pcs.len; i++) {
            missing = missing || t->pcs.items[i].version.len == 0;
        }
        if (t->delivers && missing) {
            s = pr_delivery_run_of(l, t, &run, err);
        }
    }
    if (s == status_ok && run.held) {
        // A landing's batch holds its delivery and has no run to read yet.
        pr_delivery_run_drop(&run);
    }
    if (s == status_ok && run.some) {
        pr_read_run_words(l, t, &pcs, &run);
    }
    bool settled = true;
    bool failed = false;
    for (size_t i = 0; s == status_ok && i < t->pcs.len; i++) {
        const struct sproto_pc_result *r = &t->pcs.items[i];
        settled = settled && (r->version.len > 0 || r->failed.len > 0 || r->away);
        // A PC checked out takes the release at its next catch-up, so it holds nothing.
        failed = failed || (r->failed.len > 0 && !r->away);
    }
    if (s == status_ok && settled && failed) {
        pr_install_failed(n, t, &run, problem);
    } else if (s == status_ok && settled) {
        s = pr_pcs_running(l, t, err);
        *done = s == status_ok;
    }
    pr_delivery_run_drop(&run);
    pr_pc_reports_drop(&reports);
    forgejo_list_drop(&decl_string, &away);
    forgejo_list_drop(&decl_string, &pcs);
    return s;
}
