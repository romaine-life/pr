// Following a delivery (chunk 2b): which home PCs a release goes to, read from the app's manifest at
// its tag (package.toml, else at-app.toml, else at-app.json; SO-15, ORD-952), at-update's list, the words a delivery is read
// with, and one look at a delivery against a stand-in Forgejo.
#include "../src/internal.h"

#include <ammon_test.h>
#include <stdio.h>

#include "platform/thread.h"
#include "server.h"

// ---- The stand-in

// Paths (the query dropped) and their answers, whatever the method.
struct site {
    size_t count;
    struct buf paths[32];
    struct buf bodies[32];
};

static void site_set(struct site *s, str path, str body) {
    CHECK_LT(s->count, sizeof s->paths / sizeof s->paths[0]);
    s->paths[s->count] = pr_buf_of(path);
    s->bodies[s->count] = pr_buf_of(body);
    s->count++;
}

static void site_drop(struct site *s) {
    for (size_t i = 0; i < s->count; i++) {
        buf_drop(&s->paths[i]);
        buf_drop(&s->bodies[i]);
    }
    s->count = 0;
}

static void serve_site(void *ctx, size_t, const struct seen *req, struct conn *c) {
    const struct site *s = ctx;
    str target = buf_str(&req->target);
    str path = target;
    str query = STR("");
    pr_cut(target, STR("?"), &path, &query);
    pr_strip_prefix(path, STR("/api/v1"), &path);
    for (size_t i = 0; i < s->count; i++) {
        if (str_eq(buf_str(&s->paths[i]), path)) {
            server_reply(c, 200, buf_str(&s->bodies[i]));
            return;
        }
    }
    server_reply(c, 404, STR("{\"message\":\"not found\"}"));
}

static struct forgejo_client *client_of(struct server *srv) {
    char base[96];
    snprintf(base, sizeof base, "http://%s/api/v1", srv->addr);
    return forgejo_client_at(str_from(base), STR("t"), &(struct netclient_options){.no_retry = true});
}

static int64_t usual_none(void *, str, str) {
    return 0;
}

static int64_t now_of(void *context) {
    return *(const int64_t *)context;
}

// A file of repo, as the stand-in serves it (its ref dropped: each repo here has one).
static void site_file(struct site *s, str repo, str path, str body) {
    struct buf p;
    buf_init(&p, alloc_heap());
    buf_format(&p, "/repos/%.*s/raw/%.*s", (int)repo.len, repo.ptr, (int)path.len, path.ptr);
    site_set(s, buf_str(&p), body);
    buf_drop(&p);
}

// ---- Which PCs a release goes to

// shell-config-profile-home's machine list as it reads on main (2026-12-06): four PCs, none with a
// forgejoRunner entry.
#define STATE "{\"machines\":{\"nelsonpc\":{},\"upstairspc\":{},\"treadmill\":{},\"nelsonlaptop\":{}}}"

// The head of forgejo-runner's at-app.toml on main (v13.2.1.13), a literal-string path in it.
#define RUNNER_TOML                                                                                                \
    "schema = 1\n"                                                                                                 \
    "\n"                                                                                                           \
    "[apps.forgejo-runner]\n"                                                                                      \
    "entry = \"forgejo-runner.exe\"\n"                                                                             \
    "targets = [\"upstairspc\", \"nelsonpc\"]\n"                                                                   \
    "\n"                                                                                                           \
    "[apps.forgejo-runner.assets]\n"                                                                               \
    "\"forgejo-{tag}-windows-amd64.exe\" = \"forgejo-runner.exe\"\n"                                               \
    "\n"                                                                                                           \
    "[[apps.forgejo-runner.registers.logs]]\n"                                                                     \
    "app = \"forgejo-runner\"\n"                                                                                   \
    "path = '%USERPROFILE%\\.forgejo-runner\\daemon.log'\n"

#define RUNNER_JSON                                                                                                \
    "{\"schema\":1,\"apps\":{\"forgejo-runner\":{\"entry\":\"forgejo-runner.exe\",\"targets\":[\"treadmill\"]}}}"

// The same app's package.toml, the manifest's name once at-update is package-tool (ORD-952).
#define RUNNER_PACKAGE                                                                                             \
    "schema = 1\n"                                                                                                 \
    "\n"                                                                                                           \
    "[apps.forgejo-runner]\n"                                                                                      \
    "entry = \"forgejo-runner.exe\"\n"                                                                             \
    "targets = [\"nelsonlaptop\"]\n"

#define RUNNER "nelsong6/forgejo-runner"
#define TAG "v13.2.1.13"

// A look whose Forgejo has only the home PCs' list and the files given.
struct files {
    struct site site;
    struct server *srv;
    struct pr_look look;
};

static void files_start(struct files *f) {
    site_file(&f->site, STR("romaine-life/shell-config-profile-home"), STR("machine/state.json"), STR(STATE));
    f->srv = server_start(serve_site, &f->site);
    f->look = (struct pr_look){.forge = client_of(f->srv), .usual = usual_none};
}

static void files_stop(struct files *f) {
    forgejo_client_free(f->look.forge);
    server_stop(f->srv);
    site_drop(&f->site);
}

// The PCs tool's release at tag in repo goes to, joined with spaces.
static void pcs_of(struct files *f, str repo, str tag, str tool, struct buf *out) {
    struct forgejo_strings pcs = {0};
    struct forgejo_strings away = {0};
    struct pr_error err;
    if (pr_look_pcs(&f->look, repo, tag, tool, &pcs, &away, &err) != status_ok) {
        buf_put(out, STR("failed: "));
        buf_put(out, pr_error_text(&err));
    }
    for (size_t i = 0; i < pcs.len; i++) {
        if (i > 0) {
            buf_put_byte(out, ' ');
        }
        buf_put(out, buf_str(&pcs.items[i]));
    }
    forgejo_list_drop(&decl_string, &away);
    forgejo_list_drop(&decl_string, &pcs);
}

static void expect_pcs(struct files *f, str repo, str tag, str tool, const char *want) {
    struct buf got;
    buf_init(&got, alloc_heap());
    pcs_of(f, repo, tag, tool, &got);
    EXPECT_STR_EQ(buf_str(&got), str_from(want));
    buf_drop(&got);
}

static void expect_tool(struct files *f, str repo, str tag, const char *want) {
    struct buf got;
    buf_init(&got, alloc_heap());
    pr_tool_of(&f->look, repo, tag, &got);
    EXPECT_STR_EQ(buf_str(&got), str_from(want));
    buf_drop(&got);
}

TEST(forgejo_runner_goes_to_its_toml_targets) {
    // Before SO-15 only at-app.json was read: with none, forgejo-runner went to the PCs with a
    // forgejoRunner entry, which none has, so the delivery waited for no PC.
    struct files f = {0};
    site_file(&f.site, STR(RUNNER), STR("at-app.toml"), STR(RUNNER_TOML));
    files_start(&f);
    expect_pcs(&f, STR(RUNNER), STR(TAG), STR("forgejo-runner"), "nelsonpc upstairspc");
    expect_tool(&f, STR(RUNNER), STR(TAG), "forgejo-runner");
    files_stop(&f);
}

TEST(package_toml_first_then_at_app_toml_then_json_then_none) {
    // package.toml wins over the older names, as in pipeline-templates' appManifests.
    struct files all = {0};
    site_file(&all.site, STR(RUNNER), STR("package.toml"), STR(RUNNER_PACKAGE));
    site_file(&all.site, STR(RUNNER), STR("at-app.toml"), STR(RUNNER_TOML));
    site_file(&all.site, STR(RUNNER), STR("at-app.json"), STR(RUNNER_JSON));
    files_start(&all);
    expect_pcs(&all, STR(RUNNER), STR(TAG), STR("forgejo-runner"), "nelsonlaptop");
    files_stop(&all);
    // at-app.toml wins where a tag has it and at-app.json.
    struct files both = {0};
    site_file(&both.site, STR(RUNNER), STR("at-app.toml"), STR(RUNNER_TOML));
    site_file(&both.site, STR(RUNNER), STR("at-app.json"), STR(RUNNER_JSON));
    files_start(&both);
    expect_pcs(&both, STR(RUNNER), STR(TAG), STR("forgejo-runner"), "nelsonpc upstairspc");
    files_stop(&both);
    // A release from before the move has only at-app.json.
    struct files json = {0};
    site_file(&json.site, STR(RUNNER), STR("at-app.json"), STR(RUNNER_JSON));
    files_start(&json);
    expect_pcs(&json, STR(RUNNER), STR(TAG), STR("forgejo-runner"), "treadmill");
    files_stop(&json);
    // Neither: forgejo-runner goes only where a runner is set up, here nowhere; any other app goes
    // to every PC.
    struct files neither = {0};
    files_start(&neither);
    expect_pcs(&neither, STR(RUNNER), STR(TAG), STR("forgejo-runner"), "");
    expect_pcs(&neither, STR("o/tool"), STR("v1"), STR("tool"), "nelsonlaptop nelsonpc treadmill upstairspc");
    files_stop(&neither);
}

TEST(an_unreadable_toml_is_every_pc) {
    // at-update refuses it on every PC and says why, so every PC is waited for (AGT-84).
    struct files f = {0};
    site_file(&f.site, STR(RUNNER), STR("at-app.toml"), STR("schema = = 1"));
    files_start(&f);
    expect_pcs(&f, STR(RUNNER), STR(TAG), STR("forgejo-runner"), "nelsonlaptop nelsonpc treadmill upstairspc");
    files_stop(&f);
}

TEST(tool_of_reads_toml_with_its_only_app) {
    struct files f = {0};
    site_file(&f.site, STR("o/repo"), STR("at-app.toml"), STR("schema = 1\n[apps.other]\nentry = 'other.exe'\n"));
    site_file(&f.site, STR("o/pkg"), STR("package.toml"), STR("schema = 1\n[apps.named]\nentry = 'named.exe'\n"));
    files_start(&f);
    expect_tool(&f, STR("o/repo"), STR("v1"), "other");
    expect_tool(&f, STR("o/pkg"), STR("v1"), "named");
    // A repo with no manifest is installed as its name.
    expect_tool(&f, STR("o/plain"), STR("v1"), "plain");
    files_stop(&f);
}

TEST(a_checked_out_pc_is_named) {
    struct files f = {0};
    site_file(&f.site, STR(PR_SUITES_REPO), STR("home-sync/checked-out.json"), STR("[\"treadmill\"]"));
    files_start(&f);
    struct forgejo_strings pcs = {0};
    struct forgejo_strings away = {0};
    struct pr_error err;
    CHECK_EQ(pr_look_pcs(&f.look, STR("o/tool"), STR("v1"), STR("tool"), &pcs, &away, &err), status_ok);
    EXPECT_EQ(pcs.len, 4U);
    CHECK_EQ(away.len, 1U);
    EXPECT_STR_EQ(buf_str(&away.items[0]), STR("treadmill"));
    forgejo_list_drop(&decl_string, &away);
    forgejo_list_drop(&decl_string, &pcs);
    files_stop(&f);
}

// ---- at-update's list

// at-update v0.1.87's answer, cut to two apps.
TEST(reads_at_update_list) {
    str text = STR("[at-claude]\n"
                   "repo = \"ix/at-claude\"\n"
                   "tag = \"v0.1.420\"\n"
                   "kind = \"program\"\n"
                   "entry = \"at-claude.exe\"\n"
                   "folder = 'C:\\Program Files\\at-home\\at-claude\\current'\n"
                   "\n"
                   "[[at-claude.logs]]\n"
                   "app = \"at-claude\"\n"
                   "path = '%LOCALAPPDATA%\\at-claude\\at-claude.log'\n"
                   "\n"
                   "[spirelens]\n"
                   "repo = \"romaine-life/spirelens\"\n"
                   "tag = \"v0.5.16\"\n"
                   "kind = \"sts2-mod\"\n");
    struct pr_installs got = {0};
    struct pr_error err;
    CHECK_EQ(pr_parse_list(text, &got, &err), status_ok);
    EXPECT_EQ(got.len, 2U);
    const struct pr_install *a = pr_installed_of(&got, STR("ix/at-claude"));
    CHECK(a != nullptr);
    EXPECT_STR_EQ(buf_str(&a->tool), STR("at-claude"));
    EXPECT_STR_EQ(buf_str(&a->tag), STR("v0.1.420"));
    const struct pr_install *s = pr_installed_of(&got, STR("romaine-life/spirelens"));
    CHECK(s != nullptr);
    EXPECT_STR_EQ(buf_str(&s->tag), STR("v0.5.16"));
    pr_installs_drop(&got);
    CHECK_EQ(pr_parse_list(STR(""), &got, &err), status_ok);
    EXPECT_EQ(got.len, 0U);
    pr_installs_drop(&got);
    EXPECT_EQ(pr_parse_list(STR("[x\n"), &got, &err), status_failed);
    pr_installs_drop(&got);
    // Reading what this PC installed starts no outsider: it says so.
    EXPECT_EQ(pr_read_installed(&got, &err), status_failed);
    EXPECT(str_find(pr_error_text(&err), STR("isn't in the C pr")) < pr_error_text(&err).len);
    pr_installs_drop(&got);
}

// ---- The words a delivery is read with

TEST(release_tags_compare_by_their_numbers) {
    EXPECT(pr_at_least(STR("v13.2.1.13"), STR("v13.2.1.9")));
    EXPECT(!pr_at_least(STR("v1.2.3"), STR("v1.10.0")));
    EXPECT(pr_at_least(STR("v1.2.3"), STR("v1.2.3")));
    EXPECT(pr_go_at_least(STR("v1.10.0"), STR("v1.9.0")));
    EXPECT(!pr_go_at_least(STR("v1.9.0"), STR("v1.10.0")));
}

TEST(a_go_mod_says_what_it_requires) {
    str gomod = STR("module example.com/app\n\ngo 1.24\n\nrequire (\n\texample.com/lib v1.4.0\n"
                    "\texample.com/library v2.0.0\n)\n");
    EXPECT_STR_EQ(pr_required(gomod, STR("example.com/lib")), STR("v1.4.0"));
    EXPECT_STR_EQ(pr_required(gomod, STR("example.com/li")), STR(""));
    str groups[2] = {0};
    CHECK(pr_match_groups(pr_pattern_module_line, gomod, groups, 2));
    EXPECT_STR_EQ(groups[1], STR("example.com/app"));
}

TEST(a_push_runs_a_workflow_on_its_branches) {
    str on_main = STR("name: CI\non:\n  push:\n    branches: [main]\n  workflow_dispatch:\njobs: {}\n");
    EXPECT(pr_push_runs_on(on_main, STR("main")));
    EXPECT(!pr_push_runs_on(on_main, STR("dev")));
    EXPECT(!pr_push_path_filtered(on_main));
    str paths = STR("on:\n  push:\n    paths: ['src/**']\n");
    EXPECT(pr_push_path_filtered(paths));
    EXPECT_STR_EQ(pr_workflow_title(on_main, STR("ci.yml")), STR("CI"));
    EXPECT_STR_EQ(pr_workflow_title(paths, STR("ci.yml")), STR("ci.yml"));
}

TEST(a_late_step_waits_three_times_its_usual) {
    EXPECT_EQ(pr_late_after(0), 1800);
    EXPECT_EQ(pr_late_after(60), 600);
    EXPECT_EQ(pr_late_after(600), 1800);
}

// ---- One look at a delivery

TEST(a_release_holding_the_merge_delivers_a_repo_off_the_suites) {
    struct site s = {0};
    site_set(&s, STR("/repos/o/app/topics"), STR("{\"topics\":[]}"));
    site_set(&s, STR("/repos/o/app/releases"),
             STR("[{\"tag_name\":\"v1.0.0\",\"target_commitish\":\"abc1234\",\"draft\":false,"
                 "\"created_at\":\"2026-12-05T10:00:00Z\","
                 "\"html_url\":\"https://forgejo.romaine.life/o/app/releases/tag/v1.0.0\"}]"));
    site_set(&s, STR("/repos/o/app/pulls/5"),
             STR("{\"number\":5,\"body\":\"Fixes https://openproject.home.romaine.life/wp/ORD-1 at last\"}"));
    struct server *srv = server_start(serve_site, &s);
    int64_t merged = forgejo_unix(STR("2026-12-05T09:59:00Z"));
    int64_t now = merged + 300;
    struct pr_look l = {.forge = client_of(srv), .context = &now, .usual = usual_none, .now = now_of};
    struct sproto_note n = {0};
    pr_record_copy(&sproto_note_decl, &(struct sproto_note){0}, &n);
    pr_buf_set(&n.host, STR(FORGEJO_HOST));
    pr_buf_set(&n.repo, STR("o/app"));
    n.number = 5;
    pr_buf_set(&n.merge, STR("abc1234"));
    pr_buf_set(&n.release, STR(SPROTO_CHECK_PASSED));
    n.merged = merged;
    struct sproto_delivery d = {0};
    struct buf problem;
    buf_init(&problem, alloc_heap());
    struct sproto_timings times = {0};
    struct pr_error err;
    CHECK_EQ(pr_advance(&l, &n, &d, &problem, &times, &err), status_ok);
    EXPECT(d.done);
    EXPECT_STR_EQ(buf_str(&problem), STR(""));
    EXPECT_STR_EQ(buf_str(&d.ticket), STR("https://openproject.home.romaine.life/wp/ORD-1"));
    CHECK_EQ(d.targets.len, 1U);
    const struct sproto_target *t = &d.targets.items[0];
    EXPECT_STR_EQ(buf_str(&t->tag), STR("v1.0.0"));
    EXPECT(t->released && t->followed && t->deployed && t->applied && t->done);
    CHECK_EQ(times.len, 1U);
    EXPECT_EQ(times.items[0].seconds, 300);
    EXPECT_STR_EQ(buf_str(&times.items[0].source), STR("forgejo.romaine.life/o/app#5 v1.0.0"));
    sproto_timings_drop(&times);
    buf_drop(&problem);
    decl_drop(&sproto_delivery_decl, &d);
    decl_drop(&sproto_note_decl, &n);
    forgejo_client_free(l.forge);
    server_stop(srv);
    site_drop(&s);
}

TEST(a_rerun_is_refused_without_a_reason) {
    struct sproto_note n = {0};
    pr_record_copy(&sproto_note_decl, &(struct sproto_note){0}, &n);
    pr_buf_set(&n.host, STR(FORGEJO_HOST));
    pr_buf_set(&n.repo, STR("o/app"));
    pr_buf_set(&n.merge, STR("abc1234"));
    int64_t now = 100;
    struct pr_look l = {.context = &now, .usual = usual_none, .now = now_of};
    struct sproto_delivery d = {0};
    struct forgejo_strings ran = {0};
    struct pr_error err;
    EXPECT_EQ(pr_deliver_rerun(&l, &n, &d, STR("  "), &ran, &err), status_failed);
    EXPECT_STR_EQ(pr_error_text(&err), STR("say why it failed outside the change"));
    EXPECT_EQ(d.targets.len, 1U);
    EXPECT_EQ(ran.len, 0U);
    pr_buf_set(&n.host, STR(""));
    EXPECT_EQ(pr_rerun_open(&l, &n, STR("runner died"), &ran, &err), status_failed);
    EXPECT_STR_EQ(pr_error_text(&err), STR("strip-owner reruns only a Forgejo PR's runs"));
    forgejo_list_drop(&decl_string, &ran);
    decl_drop(&sproto_delivery_decl, &d);
    decl_drop(&sproto_note_decl, &n);
}

// ---- Asking Argo CD to refresh an app still before the change (ORD-1091)

// The home cluster as a look sees it: one app built from o/app, the refreshes asked of it, and
// what its events say.
struct argo_stand_in {
    struct cluster_app app;
    int asks;
    bool refuse;
    bool off_home; // the app is AKS's, not the home cluster's
};

STATUS static enum status stand_in_apps(void *context, struct cluster_apps *out, struct pr_error *err) {
    (void)err;
    const struct argo_stand_in *x = context;
    cluster_app_copy(DECL_PUSH(*out, alloc_heap()), &x->app);
    return status_ok;
}

STATUS static enum status stand_in_refresh(void *context, str app, bool *asked, struct buf *before,
                                           struct pr_error *err) {
    struct argo_stand_in *x = context;
    x->asks++;
    if (x->refuse) {
        pr_fail(err, pr_other, "the cluster answered 403 Forbidden");
        return status_failed;
    }
    if (x->off_home || !str_eq(app, buf_str(&x->app.name))) {
        return status_ok;
    }
    *asked = true;
    buf_put(before, buf_str(&x->app.reconciled));
    pr_buf_set(&x->app.refresh, STR("normal"));
    return status_ok;
}

STATUS static enum status stand_in_events(void *context, str app, struct buf *out, struct pr_error *err) {
    (void)context;
    (void)app;
    (void)err;
    buf_put(out, STR("ComparisonError: repository not accessible\n"));
    return status_ok;
}

static void stand_in_init(struct argo_stand_in *x) {
    *x = (struct argo_stand_in){0};
    pr_record_copy(&cluster_app_decl, &(struct cluster_app){0}, &x->app);
    pr_buf_set(&x->app.name, STR("web"));
    struct cluster_source *s = DECL_PUSH(x->app.sources, alloc_heap());
    pr_record_copy(&cluster_source_decl, &(struct cluster_source){0}, s);
    pr_buf_set(&s->repo, STR("o/app"));
    pr_buf_set(&x->app.sync, STR("Synced"));
    pr_buf_set(&x->app.health, STR("Healthy"));
    pr_buf_set(&x->app.reconciled, STR("2026-12-11T10:00:00Z"));
}

// A note of o/app's PR merged at abc1234, and its own target, released with no tag.
static void refresh_note(struct sproto_note *n, struct sproto_target *t) {
    pr_record_copy(&sproto_note_decl, &(struct sproto_note){0}, n);
    pr_buf_set(&n->host, STR(FORGEJO_HOST));
    pr_buf_set(&n->repo, STR("o/app"));
    pr_buf_set(&n->merge, STR("abc1234"));
    pr_record_copy(&sproto_target_decl, &(struct sproto_target){0}, t);
    pr_buf_set(&t->repo, STR("o/app"));
    t->released = true;
    t->followed = true;
}

// One look at the cluster step: what the target waits for there, and the problem.
static void deployed_look(const struct pr_look *l, const struct sproto_note *n, struct sproto_target *t,
                          struct buf *problem) {
    buf_clear(problem);
    struct pr_error err;
    CHECK_EQ(pr_deployed(l, n, t, problem, &err), status_ok);
}

// An app still before the change is asked a refresh once, waits while Argo CD refreshes it, and a
// refresh that came and went leaving it there is a problem with Argo CD's events, never asked again.
TEST(an_app_before_the_change_is_refreshed_once_and_a_refresh_that_didnt_help_is_told) {
    struct argo_stand_in x;
    stand_in_init(&x);
    struct pr_look l = {.context = &x, .cluster = stand_in_apps, .refresh = stand_in_refresh,
                        .events = stand_in_events};
    struct sproto_note n;
    struct sproto_target t;
    refresh_note(&n, &t);
    struct buf problem;
    buf_init(&problem, alloc_heap());

    deployed_look(&l, &n, &t, &problem);
    EXPECT_EQ(x.asks, 1);
    EXPECT(!t.deployed);
    EXPECT_STR_EQ(buf_str(&t.cluster), STR("asked Argo CD to refresh web, at  before the change"));
    CHECK_EQ(t.refreshes.len, 1U);
    EXPECT_STR_EQ(buf_str(&t.refreshes.items[0].before), STR("2026-12-11T10:00:00Z"));

    // Asked, and not yet compared: it waits, and asks nothing more.
    deployed_look(&l, &n, &t, &problem);
    EXPECT_EQ(x.asks, 1);
    EXPECT_STR_EQ(buf_str(&t.cluster), STR("Argo CD is refreshing web, at  before the change"));
    buf_clear(&x.app.refresh);
    deployed_look(&l, &n, &t, &problem);
    EXPECT_STR_EQ(buf_str(&t.cluster), STR("Argo CD is refreshing web, at  before the change"));
    EXPECT_STR_EQ(buf_str(&problem), STR(""));

    // Compared again, still before the change: told, with the events, and the same each look.
    pr_buf_set(&x.app.reconciled, STR("2026-12-11T10:00:05Z"));
    deployed_look(&l, &n, &t, &problem);
    EXPECT_EQ(x.asks, 1);
    EXPECT(!t.deployed);
    EXPECT(t.refreshes.items[0].failed);
    EXPECT_STR_EQ(buf_str(&t.refreshes.items[0].events), STR("ComparisonError: repository not accessible\n"));
    EXPECT(str_find(buf_str(&problem), STR("Argo CD refresh didn't reach main")) < problem.len);
    EXPECT(str_find(buf_str(&problem), STR("repository not accessible")) < problem.len);
    struct buf first;
    buf_init(&first, alloc_heap());
    buf_put(&first, buf_str(&problem));
    deployed_look(&l, &n, &t, &problem);
    EXPECT_EQ(x.asks, 1);
    EXPECT_STR_EQ(buf_str(&problem), buf_str(&first));
    buf_drop(&first);

    buf_drop(&problem);
    decl_drop(&sproto_target_decl, &t);
    decl_drop(&sproto_note_decl, &n);
    cluster_app_drop(&x.app);
}

// A refresh the cluster refuses is told at once, and not asked again.
TEST(a_refused_refresh_is_told_and_not_asked_again) {
    struct argo_stand_in x;
    stand_in_init(&x);
    x.refuse = true;
    struct pr_look l = {.context = &x, .cluster = stand_in_apps, .refresh = stand_in_refresh,
                        .events = stand_in_events};
    struct sproto_note n;
    struct sproto_target t;
    refresh_note(&n, &t);
    struct buf problem;
    buf_init(&problem, alloc_heap());
    deployed_look(&l, &n, &t, &problem);
    deployed_look(&l, &n, &t, &problem);
    EXPECT_EQ(x.asks, 1);
    CHECK_EQ(t.refreshes.len, 1U);
    EXPECT(t.refreshes.items[0].failed);
    EXPECT(str_find(buf_str(&problem), STR("strip-owner couldn't ask: the cluster answered 403 Forbidden")) <
           problem.len);
    buf_drop(&problem);
    decl_drop(&sproto_target_decl, &t);
    decl_drop(&sproto_note_decl, &n);
    cluster_app_drop(&x.app);
}

// An app on AKS, whose Argo CD polls Git itself, is asked nothing and waits as before; so does
// any app where the look has no refresh to ask.
TEST(an_app_off_the_home_cluster_just_waits) {
    struct argo_stand_in x;
    stand_in_init(&x);
    x.off_home = true;
    struct pr_look l = {.context = &x, .cluster = stand_in_apps, .refresh = stand_in_refresh,
                        .events = stand_in_events};
    struct sproto_note n;
    struct sproto_target t;
    refresh_note(&n, &t);
    struct buf problem;
    buf_init(&problem, alloc_heap());
    deployed_look(&l, &n, &t, &problem);
    EXPECT_EQ(x.asks, 1);
    EXPECT_EQ(t.refreshes.len, 0U);
    EXPECT_STR_EQ(buf_str(&t.cluster), STR("Argo CD has web at , before the change"));
    l.refresh = nullptr;
    deployed_look(&l, &n, &t, &problem);
    EXPECT_EQ(x.asks, 1);
    EXPECT_EQ(t.refreshes.len, 0U);
    EXPECT_STR_EQ(buf_str(&problem), STR(""));
    buf_drop(&problem);
    decl_drop(&sproto_target_decl, &t);
    decl_drop(&sproto_note_decl, &n);
    cluster_app_drop(&x.app);
}

// ---- Refreshing only forward (kb argo-refresh-by-delivery-chain, forward only)

// One look at web, running o/app:v1.2.0, for o/app's release v1.3.0, against a Forgejo whose main
// has gained since the change only the commit message pin says ("" for none): what it waits for
// (wait), the problem, and how many refreshes it asked.
static int forward_look(const char *pin, struct buf *wait, struct buf *problem) {
    struct site site = {0};
    site_set(&site, STR("/repos/o/app"), STR("{\"default_branch\":\"main\"}"));
    if (pin[0] == 0) {
        site_set(&site, STR("/repos/o/app/commits"), STR("[]"));
    } else {
        site_set(&site, STR("/repos/o/app/commits"), STR("[{\"sha\":\"p1\",\"parents\":[]}]"));
        struct buf commit;
        buf_init(&commit, alloc_heap());
        buf_format(&commit,
                   "{\"sha\":\"p1\",\"html_url\":\"\",\"commit\":{\"message\":\"%s\\n\\nPublished image.\","
                   "\"committer\":{\"date\":\"2026-12-11T10:00:00Z\"}}}",
                   pin);
        site_set(&site, STR("/repos/o/app/git/commits/p1"), buf_str(&commit));
        buf_drop(&commit);
    }
    struct server *srv = server_start(serve_site, &site);
    struct argo_stand_in x;
    stand_in_init(&x);
    x.app.images.some = true;
    *DECL_PUSH(x.app.images.value, alloc_heap()) = pr_buf_of(STR(FORGEJO_HOST "/o/app:v1.2.0"));
    struct pr_look l = {.forge = client_of(srv), .context = &x, .usual = usual_none, .cluster = stand_in_apps,
                        .refresh = stand_in_refresh, .events = stand_in_events};
    struct sproto_note n;
    struct sproto_target t;
    refresh_note(&n, &t);
    pr_buf_set(&t.tag, STR("v1.3.0"));
    deployed_look(&l, &n, &t, problem);
    buf_clear(wait);
    buf_put(wait, buf_str(&t.cluster));
    EXPECT(!t.deployed);
    int asks = x.asks;
    decl_drop(&sproto_target_decl, &t);
    decl_drop(&sproto_note_decl, &n);
    cluster_app_drop(&x.app);
    forgejo_client_free(l.forge);
    server_stop(srv);
    site_drop(&site);
    return asks;
}

// main pinning an older release than the change's, as a late queued push can leave it (anvil's
// v0.1.74 over v0.1.75), isn't refreshed to: told instead, for the session and hub.
TEST(an_older_pin_on_main_is_told_and_not_refreshed_to) {
    struct buf wait;
    buf_init(&wait, alloc_heap());
    struct buf problem;
    buf_init(&problem, alloc_heap());
    EXPECT_EQ(forward_look("Pin " FORGEJO_HOST "/o/app v1.1.0 (#9)", &wait, &problem), 0);
    EXPECT_CONTAINS(buf_str(&problem), "Main pins an older release: Argo CD not refreshed");
    EXPECT_CONTAINS(buf_str(&problem), "main pins app:v1.1.0, older than the change's v1.3.0");
    EXPECT_CONTAINS(buf_str(&problem), "tell hub");
    buf_drop(&problem);
    buf_drop(&wait);
}

// main pinning the change's release, or a newer one, is refreshed to.
TEST(a_pin_of_the_change_or_newer_is_refreshed_to) {
    struct buf wait;
    buf_init(&wait, alloc_heap());
    struct buf problem;
    buf_init(&problem, alloc_heap());
    EXPECT_EQ(forward_look("Pin " FORGEJO_HOST "/o/app v1.3.0 (#9)", &wait, &problem), 1);
    EXPECT_STR_EQ(buf_str(&problem), STR(""));
    EXPECT_STR_EQ(buf_str(&wait), STR("asked Argo CD to refresh web, at  before the change"));
    EXPECT_EQ(forward_look("Pin " FORGEJO_HOST "/o/app v1.4.0", &wait, &problem), 1);
    EXPECT_STR_EQ(buf_str(&problem), STR(""));
    buf_drop(&problem);
    buf_drop(&wait);
}

// The change's pin not on main yet: a refresh would move no image, so it waits for the pin.
TEST(no_pin_on_main_yet_waits_for_it) {
    struct buf wait;
    buf_init(&wait, alloc_heap());
    struct buf problem;
    buf_init(&problem, alloc_heap());
    EXPECT_EQ(forward_look("", &wait, &problem), 0);
    EXPECT_STR_EQ(buf_str(&problem), STR(""));
    EXPECT_STR_EQ(buf_str(&wait), STR("main doesn't pin app:v1.3.0 yet, so web isn't refreshed"));
    EXPECT_EQ(forward_look("Merge the docs", &wait, &problem), 0);
    EXPECT_STR_EQ(buf_str(&wait), STR("main doesn't pin app:v1.3.0 yet, so web isn't refreshed"));
    buf_drop(&problem);
    buf_drop(&wait);
}

// What this PC installed being unreadable stops only the install step: the steps before it go on.
STATUS static enum status installed_unread(void *context, struct pr_installs *out, struct pr_error *err) {
    (void)context;
    (void)out;
    pr_fail(err, pr_other, "at-update list: reading what at-update installed isn't in the C pr");
    return status_failed;
}

TEST(an_unread_install_list_waits_only_at_the_install_step) {
    struct site s = {0};
    site_set(&s, STR("/repos/o/app/topics"), STR("{\"topics\":[]}"));
    site_set(&s, STR("/repos/o/app/releases"),
             STR("[{\"tag_name\":\"v1.0.0\",\"target_commitish\":\"abc1234\",\"draft\":false,"
                 "\"created_at\":\"2026-12-05T10:00:00Z\","
                 "\"html_url\":\"https://forgejo.romaine.life/o/app/releases/tag/v1.0.0\"}]"));
    struct server *srv = server_start(serve_site, &s);
    int64_t merged = forgejo_unix(STR("2026-12-05T09:59:00Z"));
    int64_t now = merged + 300;
    struct pr_look l = {.forge = client_of(srv), .context = &now, .installed = installed_unread, .usual = usual_none,
                        .now = now_of};
    struct sproto_note n = {0};
    pr_record_copy(&sproto_note_decl, &(struct sproto_note){0}, &n);
    pr_buf_set(&n.host, STR(FORGEJO_HOST));
    pr_buf_set(&n.repo, STR("o/app"));
    n.number = 5;
    pr_buf_set(&n.merge, STR("abc1234"));
    pr_buf_set(&n.release, STR(SPROTO_CHECK_PASSED));
    n.merged = merged;
    struct sproto_delivery d = {0};
    struct buf problem;
    buf_init(&problem, alloc_heap());
    struct sproto_timings times = {0};
    struct pr_error err;
    CHECK_EQ(pr_advance(&l, &n, &d, &problem, &times, &err), status_ok);
    EXPECT(!d.done);
    EXPECT_STR_EQ(buf_str(&problem), STR(""));
    CHECK_EQ(d.targets.len, 1U);
    const struct sproto_target *t = &d.targets.items[0];
    EXPECT(t->released && t->followed && t->deployed && t->applied && !t->done);
    EXPECT_STR_EQ(buf_str(&t->tool), STR("app"));
    sproto_timings_drop(&times);
    buf_drop(&problem);
    decl_drop(&sproto_delivery_decl, &d);
    decl_drop(&sproto_note_decl, &n);
    forgejo_client_free(l.forge);
    server_stop(srv);
    site_drop(&s);
}
