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
