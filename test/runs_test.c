// A PR's runs (chunk 2a): the Go pieces they are read with (semver, durations, tabwriter, go-yaml),
// the reading of a workflow's jobs, and pull-request rerun and times against a stand-in Forgejo.
#include "../src/internal.h"

#include <test_harness.h>
#include <stdio.h>

#include "platform/thread.h"
#include "server.h"

// ---- The stand-in

// Paths and their answers, whatever the method: a path set with its query answers only that
// query, else the query is dropped.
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
    struct buf full;
    buf_init(&full, alloc_heap());
    buf_format(&full, "%.*s?%.*s", (int)path.len, path.ptr, (int)query.len, query.ptr);
    for (size_t i = 0; i < s->count; i++) {
        if (str_eq(buf_str(&s->paths[i]), buf_str(&full))) {
            buf_drop(&full);
            server_reply(c, 200, buf_str(&s->bodies[i]));
            return;
        }
    }
    buf_drop(&full);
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

static void run_target(struct pr_log_target *t) {
    str args[] = {STR("https://forgejo.romaine.life/o/app/actions/runs/7")};
    size_t used = 0;
    struct pr_error err;
    CHECK_EQ(pr_parse_log_target(args, 1, t, &used, &err), status_ok);
    CHECK_EQ(used, 1U);
}

#define RUN_7                                                                                                      \
    "{\"workflow_runs\":[{\"id\":70,\"workflow_id\":\"ci.yml\",\"commit_sha\":\"abcdef1234\",\"status\":\"success\",\"index_in_repo\":7,"        \
    "\"created\":\"2026-12-05T10:00:00Z\",\"stopped\":\"2026-12-05T10:05:00Z\"}]}"

static void job_json(struct buf *out, int id, const char *name, const char *status, const char *needs, int place,
                     int task) {
    buf_format(out,
               "%s{\"id\":%d,\"name\":\"%s\",\"status\":\"%s\",\"needs\":%s,\"task_id\":%d,"
               "\"html_url\":\"https://forgejo.romaine.life/o/app/actions/runs/7/jobs/%d\"}",
               out->len > 1 ? "," : "", id, name, status, needs, task, place);
}

// ---- The Go pieces

TEST(semver_is_gos) {
    EXPECT(pr_semver_valid(STR("v1.2.3")));
    EXPECT(pr_semver_valid(STR("v1")));
    EXPECT(pr_semver_valid(STR("v1.2")));
    EXPECT(pr_semver_valid(STR("v1.2.3-rc.1+build.5")));
    EXPECT(!pr_semver_valid(STR("1.2.3")));
    EXPECT(!pr_semver_valid(STR("v01.2.3")));
    EXPECT(!pr_semver_valid(STR("v1.2.3-01")));
    EXPECT(!pr_semver_valid(STR("v1.2.3-")));
    EXPECT(!pr_semver_valid(STR("v1.2.3+")));
    EXPECT_EQ(pr_semver_compare(STR("v1.2.3"), STR("v1.10.0")), -1);
    EXPECT_EQ(pr_semver_compare(STR("v1.0.0-rc.1"), STR("v1.0.0")), -1);
    EXPECT_EQ(pr_semver_compare(STR("v1.0.0-alpha"), STR("v1.0.0-alpha.1")), -1);
    EXPECT_EQ(pr_semver_compare(STR("v1.0.0-2"), STR("v1.0.0-10")), -1);
    EXPECT_EQ(pr_semver_compare(STR("v1.0.0-alpha.beta"), STR("v1.0.0-alpha.1")), 1);
    EXPECT_EQ(pr_semver_compare(STR("v1"), STR("v1.0.0")), 0);
    EXPECT_EQ(pr_semver_compare(STR("v1.0.0+a"), STR("v1.0.0+b")), 0);
    EXPECT_EQ(pr_semver_compare(STR("junk"), STR("v0.0.1")), -1);
    EXPECT_EQ(pr_semver_compare(STR("junk"), STR("bad")), 0);
}

static void expect_took(int64_t ns, const char *want) {
    struct buf b;
    buf_init(&b, alloc_heap());
    pr_took(ns, &b);
    EXPECT_STR_EQ(buf_str(&b), str_from(want));
    buf_drop(&b);
}

TEST(a_span_is_said_as_gos_duration_to_the_second) {
    const int64_t s = 1000000000;
    expect_took(0, "0s");
    expect_took(-5 * s, "0s");
    expect_took(174 * s + s / 4, "2m54s");
    expect_took(s + s / 2, "2s");
    expect_took(s / 2 - 1, "0s");
    expect_took(300 * s, "5m0s");
    expect_took(3661 * s, "1h1m1s");
    expect_took(7200 * s, "2h0m0s");
}

TEST(the_table_lines_up_as_gos_tabwriter) {
    struct pr_table t;
    pr_table_init(&t);
    pr_table_say(&t, "  job\tstatus\t\n");
    pr_table_say(&t, "  a-long-name\tok\t\n");
    pr_table_say(&t, "no tabs here\n");
    pr_table_say(&t, "  x\ty\t\n");
    struct buf out;
    buf_init(&out, alloc_heap());
    pr_table_flush(&t, pr_out_buf(&out));
    pr_table_drop(&t);
    EXPECT_STR_EQ(buf_str(&out), STR("  job          status  \n"
                                     "  a-long-name  ok      \n"
                                     "no tabs here\n"
                                     "  x  y  \n"));
    buf_drop(&out);
}

TEST(a_name_is_cut_to_fit_the_table) {
    struct buf b;
    buf_init(&b, alloc_heap());
    pr_shown_name(STR("build (rust, windows-latest, nightly, with-features-all)"), &b);
    EXPECT_STR_EQ(buf_str(&b), STR("build (rust, windows-latest, nightly, with-feat\u2026"));
    buf_clear(&b);
    pr_shown_name(STR("short"), &b);
    EXPECT_STR_EQ(buf_str(&b), STR("short"));
    buf_clear(&b);
    pr_quote(STR("a \"b\"\n\x01"), &b);
    EXPECT_STR_EQ(buf_str(&b), STR("\"a \\\"b\\\"\\n\\x01\""));
    buf_drop(&b);
}

TEST(a_run_page_names_its_repo_run_and_job) {
    str repo;
    int64_t run = 0;
    int64_t job = 0;
    CHECK(pr_run_url(STR("https://forgejo.romaine.life/o/app/actions/runs/7/jobs/2"), &repo, &run, &job));
    EXPECT_STR_EQ(repo, STR("o/app"));
    EXPECT_EQ(run, 7);
    EXPECT_EQ(job, 2);
    CHECK(pr_run_url(STR("https://forgejo.romaine.life/o/app/actions/runs/7"), &repo, &run, &job));
    EXPECT_EQ(job, -1);
    EXPECT(!pr_run_url(STR("https://github.com/o/app/actions/runs/7"), &repo, &run, &job));
    EXPECT(!pr_run_url(STR("https://forgejo.romaine.life/o/app/pulls/7"), &repo, &run, &job));
}

// ---- A workflow file

static const char workflow[] = "x-common: &common\n"
                               "  if: ${{ always() }}\n"
                               "jobs:\n"
                               "  build:\n"
                               "    name: Build\n"
                               "    runs-on: ubuntu\n"
                               "  test:\n"
                               "    <<: *common\n"
                               "    needs: build\n"
                               "  deploy:\n"
                               "    needs: [build, test]\n"
                               "    if: |\n"
                               "      github.ref == 'refs/heads/main'\n"
                               "      && success()\n"
                               "    uses: ./.forgejo/workflows/deploy.yml\n"
                               "  matrix:\n"
                               "    name: lint ${{ matrix.os }}\n";

TEST(a_workflow_reads_as_go_yaml_reads_it) {
    struct pr_workflow doc = {0};
    struct buf err;
    buf_init(&err, alloc_heap());
    CHECK(pr_workflow_read(str_from(workflow), &doc, &err));
    EXPECT(doc.has_jobs);
    CHECK_EQ(doc.job_count, 4U);
    EXPECT_STR_EQ(buf_str(&doc.jobs[0].key), STR("build"));
    EXPECT_STR_EQ(buf_str(&doc.jobs[0].name), STR("Build"));

    const struct pr_workflow_job *test = pr_workflow_job(&doc, STR("test"));
    CHECK(test != nullptr);
    struct buf cond;
    buf_init(&cond, alloc_heap());
    pr_condition(buf_str(&pr_workflow_node(&doc, test->if_node)->value), &cond);
    EXPECT_STR_EQ(buf_str(&cond), STR("always()"));
    struct forgejo_strings needs = {0};
    pr_str_list(&doc, test->needs, &needs);
    CHECK_EQ(needs.len, 1U);
    EXPECT_STR_EQ(buf_str(&needs.items[0]), STR("build"));
    forgejo_list_drop(&decl_string, &needs);

    const struct pr_workflow_job *deploy = pr_workflow_job(&doc, STR("deploy"));
    CHECK(deploy != nullptr);
    buf_clear(&cond);
    pr_condition(buf_str(&pr_workflow_node(&doc, deploy->if_node)->value), &cond);
    EXPECT_STR_EQ(buf_str(&cond), STR("github.ref == 'refs/heads/main' && success()"));
    EXPECT(pr_match(pr_pattern_status_check, buf_str(&cond), 0, nullptr, nullptr, nullptr));
    pr_str_list(&doc, deploy->needs, &needs);
    CHECK_EQ(needs.len, 2U);
    EXPECT_STR_EQ(buf_str(&needs.items[1]), STR("test"));
    forgejo_list_drop(&decl_string, &needs);
    EXPECT_STR_EQ(buf_str(&deploy->uses), STR("./.forgejo/workflows/deploy.yml"));
    EXPECT(pr_workflow_job(&doc, STR("build"))->if_node == PR_YAML_NONE);

    EXPECT(pr_find_job(&doc, STR("Build")) == pr_workflow_job(&doc, STR("build")));
    EXPECT(pr_find_job(&doc, STR("test (a, b)")) == test);
    EXPECT(pr_find_job(&doc, STR("lint ubuntu")) == pr_workflow_job(&doc, STR("matrix")));
    EXPECT(pr_find_job(&doc, STR("nothing")) == nullptr);
    buf_drop(&cond);
    buf_drop(&err);
    pr_workflow_drop(&doc);
}

TEST(a_broken_workflow_is_an_error) {
    static const char *const broken[] = {
        "jobs: [a\n",
        "jobs:\n  a:\n    name: x\n  a:\n    name: y\n",
        "jobs: *nowhere\n",
    };
    for (size_t i = 0; i < sizeof broken / sizeof broken[0]; i++) {
        struct pr_workflow doc = {0};
        struct buf err;
        buf_init(&err, alloc_heap());
        EXPECT(!pr_workflow_read(str_from(broken[i]), &doc, &err));
        EXPECT(str_starts_with(buf_str(&err), STR("yaml: ")));
        buf_drop(&err);
        pr_workflow_drop(&doc);
    }
    struct pr_workflow doc = {0};
    struct buf err;
    buf_init(&err, alloc_heap());
    EXPECT(!pr_workflow_read(STR("jobs:\n  a:\n    name: x\n  a:\n    name: y\n"), &doc, &err));
    EXPECT_STR_EQ(buf_str(&err), STR("yaml: unmarshal errors:\n  line 4: mapping key \"a\" already defined at line 2"));
    buf_drop(&err);
    pr_workflow_drop(&doc);
}

// ---- pull-request rerun

static void rerun_site(struct site *s, bool failed) {
    *s = (struct site){0};
    site_set(s, STR("/repos/o/app/actions/runs"), STR(RUN_7));
    struct buf b;
    buf_init(&b, alloc_heap());
    buf_put(&b, STR("["));
    job_json(&b, 11, "build", failed ? "failure" : "success", "[]", 0, 1);
    job_json(&b, 12, "test", failed ? "failure" : "success", "[\"build\"]", 1, 2);
    job_json(&b, 13, "deploy", failed ? "skipped" : "success", "[\"__namespace.abc.test\"]", 2, 0);
    job_json(&b, 14, "lint", "success", "[]", 3, 4);
    buf_put(&b, STR("]"));
    site_set(s, STR("/repos/o/app/actions/runs/70/jobs"), buf_str(&b));
    buf_drop(&b);
    site_set(s, STR("/repos/o/app/actions/jobs/11/rerun"), STR("{}"));
    site_set(s, STR("/repos/o/app/actions/jobs/14/rerun"), STR("{}"));
}

TEST(rerun_reruns_the_first_failure_and_says_what_follows_it) {
    struct site s;
    rerun_site(&s, true);
    struct server *srv = server_start(serve_site, &s);
    struct forgejo_client *c = client_of(srv);
    struct pr_log_target t;
    run_target(&t);
    struct buf out;
    buf_init(&out, alloc_heap());
    struct pr_error err;
    CHECK_EQ(pr_rerun_on(c, &t, STR(""), pr_out_buf(&out), &err), status_ok);
    EXPECT_STR_EQ(buf_str(&out), STR("reran build, with test, deploy after it: "
                                     "https://forgejo.romaine.life/o/app/actions/runs/7\n"
                                     "follow it with pull-request logs <that URL> --follow\n"));
    buf_clear(&out);
    CHECK_EQ(pr_rerun_on(c, &t, STR("lint"), pr_out_buf(&out), &err), status_ok);
    EXPECT_STR_EQ(buf_str(&out), STR("reran lint: https://forgejo.romaine.life/o/app/actions/runs/7\n"
                                     "follow it with pull-request logs <that URL> --follow\n"));
    buf_clear(&out);
    EXPECT_EQ(pr_rerun_on(c, &t, STR("nope"), pr_out_buf(&out), &err), status_failed);
    EXPECT_STR_EQ(pr_error_text(&err), STR("no job named \"nope\"; there are: build, test, deploy, lint"));
    buf_drop(&out);
    pr_log_target_drop(&t);
    forgejo_client_free(c);
    server_stop(srv);
    site_drop(&s);
}

TEST(rerun_with_nothing_failed_asks_for_a_job) {
    struct site s;
    rerun_site(&s, false);
    struct server *srv = server_start(serve_site, &s);
    struct forgejo_client *c = client_of(srv);
    struct pr_log_target t;
    run_target(&t);
    struct buf out;
    buf_init(&out, alloc_heap());
    struct pr_error err;
    EXPECT_EQ(pr_rerun_on(c, &t, STR(""), pr_out_buf(&out), &err), status_failed);
    EXPECT_STR_EQ(pr_error_text(&err),
                  STR("nothing failed there; name a job with --job, or give its URL, to rerun one that didn't"));
    EXPECT_STR_EQ(buf_str(&out), STR(""));
    buf_drop(&out);
    pr_log_target_drop(&t);
    forgejo_client_free(c);
    server_stop(srv);
    site_drop(&s);
}

// ---- pull-request times

static void wall(const char *stamp, struct buf *out) {
    bool ok = false;
    pr_wall_clock(pr_forgejo_time(str_from(stamp), &ok), out);
    CHECK(ok);
}

TEST(times_says_where_a_run_spent_its_time) {
    struct site s = {0};
    site_set(&s, STR("/repos/o/app/actions/runs"), STR(RUN_7));
    struct buf b;
    buf_init(&b, alloc_heap());
    buf_put(&b, STR("["));
    job_json(&b, 11, "build", "success", "[]", 0, 1);
    job_json(&b, 12, "test", "success", "[\"build\"]", 1, 2);
    job_json(&b, 13, "docs", "skipped", "[]", 2, 0);
    buf_put(&b, STR("]"));
    site_set(&s, STR("/repos/o/app/actions/runs/70/jobs"), buf_str(&b));
    site_set(&s, STR("/repos/o/app/actions/jobs/11"),
             STR("{\"id\":11,\"name\":\"build\",\"status\":\"success\",\"task_id\":1,\"steps\":["
                 "{\"number\":0,\"name\":\"Set up job\",\"status\":\"success\",\"started\":\"2026-12-05T10:00:30Z\","
                 "\"stopped\":\"2026-12-05T10:00:32Z\"},"
                 "{\"number\":1,\"name\":\"make\",\"status\":\"success\",\"started\":\"2026-12-05T10:00:32Z\","
                 "\"stopped\":\"2026-12-05T10:02:00Z\"},"
                 "{\"number\":2,\"name\":\"never\",\"status\":\"skipped\"}]}"));
    site_set(&s, STR("/repos/o/app/actions/jobs/12"),
             STR("{\"id\":12,\"name\":\"test\",\"status\":\"success\",\"needs\":[\"build\"],\"task_id\":2,"
                 "\"outputs\":{\"result\":\"ok\\nfine\"},\"steps\":["
                 "{\"number\":0,\"name\":\"Set up job\",\"status\":\"success\",\"started\":\"2026-12-05T10:02:10Z\","
                 "\"stopped\":\"2026-12-05T10:02:11Z\"},"
                 "{\"number\":1,\"name\":\"Run tests\",\"status\":\"success\",\"started\":\"2026-12-05T10:02:11Z\","
                 "\"stopped\":\"2026-12-05T10:04:41Z\"}]}"));
    struct server *srv = server_start(serve_site, &s);
    struct forgejo_client *c = client_of(srv);
    struct pr_log_target t;
    run_target(&t);
    struct buf out;
    buf_init(&out, alloc_heap());
    struct pr_error err;
    CHECK_EQ(pr_times_on(c, &t, STR(""), 0, pr_out_buf(&out), &err), status_ok);

    struct buf want;
    buf_init(&want, alloc_heap());
    buf_put(&want, STR("run 7 ci.yml (success): created "));
    wall("2026-12-05T10:00:00Z", &want);
    buf_put(&want, STR(", over "));
    wall("2026-12-05T10:05:00Z", &want);
    buf_put(&want, STR(", 5m0s, https://forgejo.romaine.life/o/app/actions/runs/7\n"));
    struct pr_table tw;
    pr_table_init(&tw);
    pr_table_say(&tw, "  job\tstatus\twaited\tran\tfrom\tto\t\n");
    struct buf from;
    struct buf to;
    buf_init(&from, alloc_heap());
    buf_init(&to, alloc_heap());
    wall("2026-12-05T10:00:30Z", &from);
    wall("2026-12-05T10:02:00Z", &to);
    pr_table_say(&tw, "  build\tsuccess\t30s\t1m30s\t%.*s\t%.*s\t\n", (int)from.len, from.ptr, (int)to.len, to.ptr);
    pr_table_say(&tw, "    0 Set up job\tsuccess\t\t2s\t\t\t\n");
    pr_table_say(&tw, "    1 make\tsuccess\t\t1m28s\t\t\t\n");
    buf_clear(&from);
    buf_clear(&to);
    wall("2026-12-05T10:02:10Z", &from);
    wall("2026-12-05T10:04:41Z", &to);
    pr_table_say(&tw, "  test\tsuccess\t10s\t2m31s\t%.*s\t%.*s\t\n", (int)from.len, from.ptr, (int)to.len, to.ptr);
    pr_table_say(&tw, "    0 Set up job\tsuccess\t\t1s\t\t\t\n");
    pr_table_say(&tw, "    1 Run tests\tsuccess\t\t2m30s\t\t\t\n");
    pr_table_flush(&tw, pr_out_buf(&want));
    pr_table_drop(&tw);
    buf_put(&want, STR("  test output result: ok\\nfine\n  skipped: docs\n"));
    EXPECT_STR_EQ(buf_str(&out), buf_str(&want));

    buf_drop(&to);
    buf_drop(&from);
    buf_drop(&want);
    buf_drop(&out);
    buf_drop(&b);
    pr_log_target_drop(&t);
    forgejo_client_free(c);
    server_stop(srv);
    site_drop(&s);
}

// ---- pull-request logs

TEST(logs_prints_a_failed_log_and_why_a_job_was_skipped) {
    struct site s = {0};
    site_set(&s, STR("/repos/o/app/actions/runs"), STR(RUN_7));
    struct buf b;
    buf_init(&b, alloc_heap());
    buf_put(&b, STR("["));
    job_json(&b, 11, "Build", "failure", "[]", 0, 1);
    job_json(&b, 13, "deploy", "skipped", "[\"build\"]", 1, 0);
    job_json(&b, 14, "notify", "skipped", "[]", 2, 0);
    buf_put(&b, STR("]"));
    site_set(&s, STR("/repos/o/app/actions/runs/70/jobs"), buf_str(&b));
    // A colour code in the log, its ESC byte put in here as a number: what the reader strips.
    struct buf log;
    buf_init(&log, alloc_heap());
    buf_put(&log, STR("2026-12-05T10:00:31.123Z "));
    buf_put_byte(&log, 27);
    buf_put(&log, STR("[31merror: boom"));
    buf_put_byte(&log, 27);
    buf_put(&log, STR("[0m\n2026-12-05T10:00:32.000Z done  \n"));
    site_set(&s, STR("/repos/o/app/actions/jobs/11/logs"), buf_str(&log));
    buf_drop(&log);
    site_set(&s, STR("/repos/o/app/raw/.forgejo/workflows/ci.yml"),
             STR("jobs:\n"
                 "  build:\n"
                 "    name: Build\n"
                 "  deploy:\n"
                 "    needs: build\n"
                 "  notify:\n"
                 "    if: ${{ github.event_name ==\n"
                 "      'push' }}\n"));
    struct server *srv = server_start(serve_site, &s);
    struct forgejo_client *c = client_of(srv);
    struct pr_log_target t;
    run_target(&t);
    struct buf out;
    buf_init(&out, alloc_heap());
    struct pr_error err;
    struct pr_log_options opt = {.step = -1};
    CHECK_EQ(pr_logs_on(c, &t, &opt, pr_out_buf(&out), &err), status_ok);
    EXPECT_STR_EQ(buf_str(&out), STR("== Build (failure)\nerror: boom\ndone\n"));
    buf_clear(&out);
    opt.job = STR("deploy");
    CHECK_EQ(pr_logs_on(c, &t, &opt, pr_out_buf(&out), &err), status_ok);
    EXPECT_STR_EQ(buf_str(&out), STR("== deploy (skipped)\nskipped: it needs build, which failed\n"));
    buf_clear(&out);
    opt.job = STR("notify");
    CHECK_EQ(pr_logs_on(c, &t, &opt, pr_out_buf(&out), &err), status_ok);
    EXPECT_STR_EQ(buf_str(&out),
                  STR("== notify (skipped)\nskipped: its condition was false: if: github.event_name == 'push'\n"));
    buf_clear(&out);
    EXPECT_EQ(pr_logs_on(c, &t, &(struct pr_log_options){.step = 1, .job = STR("")}, pr_out_buf(&out), &err),
              status_ok);
    buf_drop(&out);
    buf_drop(&b);
    pr_log_target_drop(&t);
    forgejo_client_free(c);
    server_stop(srv);
    site_drop(&s);
}

// MQ-69: a pull request opened again on a closed one's head commit. The commit's statuses name both
// pull requests' runs (Forgejo keeps the newest per context, and a context only the closed one's run
// wrote stays its); the pull request's logs read only its own run, never the closed one's failure.
TEST(a_pull_requests_runs_are_its_own_not_its_commits) {
    struct site s = {0};
    site_set(&s, STR("/repos/o/app/pulls/23"), STR("{\"number\":23,\"head\":{\"sha\":\"0c258ca000\"}}"));
    site_set(&s, STR("/repos/o/app/commits/0c258ca000/status"),
             STR("{\"statuses\":["
                 "{\"context\":\"Suite release / build (pull_request)\",\"status\":\"skipped\","
                 "\"target_url\":\"/o/app/actions/runs/85/jobs/10\"},"
                 "{\"context\":\"Suite release / check-build (pull_request)\",\"status\":\"success\","
                 "\"target_url\":\"/o/app/actions/runs/88/jobs/11\"},"
                 "{\"context\":\"Suite default / scope (pull_request)\",\"status\":\"success\","
                 "\"target_url\":\"/o/app/actions/runs/86/jobs/0\"}]}"));
    site_set(&s, STR("/repos/o/app/actions/runs?run_number=85&limit=1"),
             STR("{\"workflow_runs\":[{\"id\":850,\"index_in_repo\":85,\"event\":\"pull_request\",\"prettyref\":\"#22\"}]}"));
    site_set(&s, STR("/repos/o/app/actions/runs?run_number=86&limit=1"),
             STR("{\"workflow_runs\":[{\"id\":860,\"index_in_repo\":86,\"event\":\"pull_request\",\"prettyref\":\"#23\"}]}"));
    site_set(&s, STR("/repos/o/app/actions/runs?run_number=88&limit=1"),
             STR("{\"workflow_runs\":[{\"id\":880,\"index_in_repo\":88,\"event\":\"pull_request\",\"prettyref\":\"#23\"}]}"));
    struct server *srv = server_start(serve_site, &s);
    struct forgejo_client *c = client_of(srv);
    str args[] = {STR("o/app"), STR("23")};
    struct pr_log_target t;
    size_t used = 0;
    struct pr_error err;
    CHECK_EQ(pr_parse_log_target(args, 2, &t, &used, &err), status_ok);
    struct pr_runs runs = {0};
    CHECK_EQ(pr_target_runs(c, &t, &runs, &err), status_ok);
    CHECK_EQ(runs.len, 2U);
    EXPECT_EQ(runs.items[0], 86);
    EXPECT_EQ(runs.items[1], 88);
    pr_runs_drop(&runs);
    pr_log_target_drop(&t);

    // Before its own runs report, the closed one's are no run of its.
    str only_closed[] = {STR("o/app"), STR("24")};
    site_set(&s, STR("/repos/o/app/pulls/24"), STR("{\"number\":24,\"head\":{\"sha\":\"0c258ca000\"}}"));
    CHECK_EQ(pr_parse_log_target(only_closed, 2, &t, &used, &err), status_ok);
    EXPECT_EQ(pr_target_runs(c, &t, &runs, &err), status_failed);
    EXPECT(pr_contains(pr_error_text(&err), STR("#24 has reported on 0c258ca")));
    pr_runs_drop(&runs);
    pr_log_target_drop(&t);
    forgejo_client_free(c);
    server_stop(srv);
    site_drop(&s);
}

// MQ-69's order of events on o/app's 0c258ca000, for status, watch and ready: the closed #22's run
// 85 failed check-build on the commit; #23 was opened on the same commit, and its run 86 has passed
// its scope while its own check-build hasn't reported. Forgejo's statuses for the commit still name
// run 85's failure, which isn't #23's.
static void mq69_site(struct site *s) {
    site_set(s, STR("/repos/o/app/pulls/23"),
             STR("{\"number\":23,\"state\":\"open\",\"title\":\"Again\",\"mergeable\":true,"
                 "\"html_url\":\"https://forgejo.romaine.life/o/app/pulls/23\","
                 "\"head\":{\"sha\":\"0c258ca000\",\"ref\":\"again\"},\"base\":{\"ref\":\"main\"}}"));
    site_set(s, STR("/repos/o/app"), STR("{\"default_branch\":\"main\",\"has_actions\":true}"));
    site_set(s, STR("/repos/o/app/compare/0c258ca000...main"), STR("{\"total_commits\":0}"));
    site_set(s, STR("/repos/o/app/commits/0c258ca000/status"),
             STR("{\"statuses\":["
                 "{\"context\":\"Suite c / check-build (pull_request)\",\"status\":\"failure\","
                 "\"target_url\":\"/o/app/actions/runs/85/jobs/1\"},"
                 "{\"context\":\"Suite default / scope (pull_request)\",\"status\":\"success\","
                 "\"target_url\":\"/o/app/actions/runs/86/jobs/0\"}]}"));
    site_set(s, STR("/repos/o/app/actions/runs?run_number=85&limit=1"),
             STR("{\"workflow_runs\":[{\"id\":850,\"index_in_repo\":85,\"event\":\"pull_request\",\"prettyref\":\"#22\","
                 "\"status\":\"failure\"}]}"));
    site_set(s, STR("/repos/o/app/actions/runs?run_number=86&limit=1"),
             STR("{\"workflow_runs\":[{\"id\":860,\"index_in_repo\":86,\"event\":\"pull_request\",\"prettyref\":\"#23\","
                 "\"status\":\"success\"}]}"));
    site_set(s, STR("/repos/o/app/pulls/23/reviews"), STR("[]"));
    site_set(s, STR("/repos/o/app/pulls/23/comments"), STR("[]"));
    site_set(s, STR("/repos/o/app/issues/23/comments"), STR("[]"));
    site_set(s, STR("/repos/o/app/issues/23/timeline"), STR("[]"));
}

static struct pr_ref mq69_pr(void) {
    struct pr_ref r = {.number = 23};
    buf_init(&r.repo, alloc_heap());
    buf_put(&r.repo, STR("o/app"));
    return r;
}

// status: the closed pull request's failure isn't one of the PR's checks.
TEST(status_reads_a_pull_requests_own_checks_not_its_commits) {
    struct site s = {0};
    mq69_site(&s);
    struct server *srv = server_start(serve_site, &s);
    struct forgejo_client *c = client_of(srv);
    struct pr_ref r = mq69_pr();
    struct buf out;
    buf_init(&out, alloc_heap());
    struct pr_ci_result result;
    struct pr_error err;
    enum status st = pr_forgejo_read_on(c, &r, STR(""), pr_out_buf(&out), &result, &err);
    EXPECT_EQ(st, status_ok);
    if (st != status_ok) {
        str text = pr_error_text(&err);
        fprintf(stderr, "status failed: %.*s\n", (int)text.len, text.ptr);
    }
    EXPECT(pr_contains(buf_str(&out), STR("Suite default / scope (pull_request)")));
    EXPECT(!pr_contains(buf_str(&out), STR("check-build")));
    EXPECT_EQ(result.failing, 0);
    buf_drop(&out);
    pr_ref_drop(&r);
    forgejo_client_free(c);
    server_stop(srv);
    site_drop(&s);
}

// watch: one check, passed; nothing failing.
TEST(watch_polls_a_pull_requests_own_checks_not_its_commits) {
    struct site s = {0};
    mq69_site(&s);
    struct server *srv = server_start(serve_site, &s);
    struct forgejo_client *c = client_of(srv);
    struct pr_ref r = mq69_pr();
    struct pr_ci ci = {.c = c, .r = &r};
    buf_init(&ci.base, alloc_heap());
    struct pr_head_checks got = {0};
    struct pr_error err;
    CHECK_EQ(pr_ci_poll(&ci, &got, &err), status_ok);
    EXPECT_EQ(got.total, 1);
    EXPECT(!got.busy);
    EXPECT(str_eq(buf_str(&got.counts), STR("pending=0 failing=0 warning=0")));
    pr_head_checks_drop(&got);
    buf_drop(&ci.base);
    pr_ref_drop(&r);
    forgejo_client_free(c);
    server_stop(srv);
    site_drop(&s);
}

STATUS static enum status mq69_no_hand(const struct pr_ref *, struct pr_error *err) {
    pr_fail(err, pr_other, "not handed over in this test");
    return status_failed;
}

// ready (and so land): the head counts as settled on the PR's own passed check, not refused for
// the closed one's failure.
TEST(ready_judges_a_pull_requests_own_checks_not_its_commits) {
    struct site s = {0};
    mq69_site(&s);
    struct server *srv = server_start(serve_site, &s);
    struct forgejo_client *c = client_of(srv);
    struct pr_ref r = mq69_pr();
    struct pr_ready_options opt = {.dry_run = true};
    struct buf out;
    buf_init(&out, alloc_heap());
    struct pr_error err;
    enum status st = pr_ready_on(c, &r, &opt, pr_out_buf(&out), mq69_no_hand, &err);
    EXPECT_EQ(st, status_ok);
    if (st != status_ok) {
        str text = pr_error_text(&err);
        fprintf(stderr, "ready failed: %.*s\n", (int)text.len, text.ptr);
    }
    EXPECT(!pr_contains(buf_str(&out), STR("check-build")));
    buf_drop(&out);
    pr_ref_drop(&r);
    forgejo_client_free(c);
    server_stop(srv);
    site_drop(&s);
}

// SES-1011: a check fails while others still run. The watch ends at that poll, naming the failed
// check and the ones still pending, rather than waiting for them all (ix/entry#45 waited 35
// minutes).
static void ses1011_site(struct site *s) {
    site_set(s, STR("/repos/o/app/pulls/23"),
             STR("{\"number\":23,\"state\":\"open\",\"title\":\"Again\",\"mergeable\":true,"
                 "\"html_url\":\"https://forgejo.romaine.life/o/app/pulls/23\","
                 "\"head\":{\"sha\":\"0c258ca000\",\"ref\":\"again\"},\"base\":{\"ref\":\"main\"}}"));
    site_set(s, STR("/repos/o/app/commits/0c258ca000/status"),
             STR("{\"statuses\":["
                 "{\"context\":\"Suite c / check-build (pull_request)\",\"status\":\"failure\","
                 "\"target_url\":\"/o/app/actions/runs/86/jobs/1\"},"
                 "{\"context\":\"Suite c / test-linux (pull_request)\",\"status\":\"pending\","
                 "\"target_url\":\"/o/app/actions/runs/86/jobs/2\"},"
                 "{\"context\":\"Suite c / test-windows (pull_request)\",\"status\":\"pending\","
                 "\"target_url\":\"/o/app/actions/runs/86/jobs/3\"},"
                 "{\"context\":\"Suite default / scope (pull_request)\",\"status\":\"success\","
                 "\"target_url\":\"/o/app/actions/runs/86/jobs/0\"}]}"));
    site_set(s, STR("/repos/o/app/actions/runs?run_number=86&limit=1"),
             STR("{\"workflow_runs\":[{\"id\":860,\"index_in_repo\":86,\"event\":\"pull_request\",\"prettyref\":\"#23\","
                 "\"status\":\"running\"}]}"));
}

TEST(watch_ends_at_a_failed_check_naming_the_ones_still_pending) {
    struct site s = {0};
    ses1011_site(&s);
    struct server *srv = server_start(serve_site, &s);
    struct forgejo_client *c = client_of(srv);
    struct pr_ref r = mq69_pr();
    struct pr_ci ci = {.c = c, .r = &r};
    buf_init(&ci.base, alloc_heap());
    struct pr_head_checks got = {0};
    struct pr_error err;
    CHECK_EQ(pr_ci_poll(&ci, &got, &err), status_ok);
    EXPECT_EQ(got.total, 4);
    EXPECT(got.busy);
    EXPECT_EQ(got.failing, 1);
    EXPECT(str_eq(buf_str(&got.failed), STR("Suite c / check-build (pull_request)")));
    EXPECT(str_eq(buf_str(&got.waiting),
                  STR("Suite c / test-linux (pull_request), Suite c / test-windows (pull_request)")));
    // The first poll that sees the failure ends the watch, on no error of its own: the verdict that
    // follows is the PR's own (1 failing, 2 pending).
    struct pr_settle settle;
    pr_settle_init(&settle, 60ULL * 60 * 1000, 1000);
    bool stopped = true;
    EXPECT(pr_settle_step(&settle, 1000, &got, &ci, &stopped, &err));
    EXPECT(!stopped);
    struct pr_ci_result result = {.failing = 1, .pending = 2};
    struct pr_error verdict;
    EXPECT_EQ(pr_verdict(nullptr, &result, &verdict), status_failed);
    str text = pr_error_text(&verdict);
    EXPECT(pr_contains(text, STR("1 failing, 2 pending")));
    // While every check still runs and none failed, it waits.
    struct pr_head_checks running = {.total = 3, .busy = true};
    EXPECT(!pr_settle_step(&settle, 2000, &running, &ci, &stopped, &err));
    pr_settle_drop(&settle);
    pr_head_checks_drop(&got);
    buf_drop(&ci.base);
    pr_ref_drop(&r);
    forgejo_client_free(c);
    server_stop(srv);
    site_drop(&s);
}

// MQ-69: a watch begun while checks ran slept past its PR's landing. Each pause asked strip-owner
// to wait for the repo's next event till the watch's own deadline, and strip-owner, reading none
// of Forgejo's events, never woke it. A pause now asks for one poll's time at most, checks running
// or not, so a missed event costs one poll.
struct pause_seen {
    int waits;
    struct sproto_wait_request asked;
};

STATUS static enum status pause_dispatch(void *context, str method, str params, struct buf *result,
                                         struct error *err) {
    struct pause_seen *seen = context;
    if (str_eq(method, STR("wait"))) {
        seen->waits++;
        decl_drop(&sproto_wait_request_decl, &seen->asked);
        seen->asked = (struct sproto_wait_request){0};
        if (decl_json_read(&sproto_wait_request_decl, params, &seen->asked, alloc_heap(), err) != status_ok) {
            return status_failed;
        }
    }
    buf_put(result, STR("0"));
    return status_ok;
}

TEST(a_pause_while_checks_run_lasts_one_poll_not_the_whole_watch) {
    struct pause_seen seen = {0};
    struct sproto_local local = {.dispatch = pause_dispatch, .context = &seen};
    sproto_use_local(&local);
    struct pr_ref r = mq69_pr();
    struct pr_ci ci = {.r = &r};
    buf_init(&ci.base, alloc_heap());
    uint64_t two_hours = 2ULL * 60 * 60 * 1000;
    struct pr_error err;
    CHECK_EQ(pr_ci_pause(&ci, 7, platform_timer_ms() + two_hours, &err), status_ok);
    EXPECT_EQ(seen.waits, 1);
    EXPECT_EQ(seen.asked.seq, 7);
    EXPECT(str_eq(buf_str(&seen.asked.repo), STR("o/app")));
    EXPECT(seen.asked.seconds <= (int64_t)(pr_poll_every_ms() / 1000) + 1);
    // A deadline nearer than a poll is kept.
    CHECK_EQ(pr_ci_pause(&ci, 7, platform_timer_ms() + 3000, &err), status_ok);
    EXPECT(seen.asked.seconds <= 4);
    sproto_use_local(nullptr);
    decl_drop(&sproto_wait_request_decl, &seen.asked);
    buf_drop(&ci.base);
    pr_ref_drop(&r);
}

TEST(a_follow_settles_when_its_jobs_end) {
    struct forgejo_job_list all = {0};
    struct forgejo_job *a = DECL_PUSH(all, alloc_heap());
    a->name = pr_buf_of(STR("a"));
    a->status = pr_buf_of(STR("blocked"));
    struct forgejo_job *f = DECL_PUSH(all, alloc_heap());
    f->name = pr_buf_of(STR("f"));
    f->status = pr_buf_of(STR("running"));
    struct pr_jobs picked = {0};
    pr_jobs_push(&picked, &all.items[0]);
    EXPECT(!pr_settled(&picked, &all));
    pr_buf_set(&all.items[1].status, STR("failure"));
    EXPECT(pr_settled(&picked, &all));
    pr_jobs_push(&picked, &all.items[1]);
    struct pr_error err;
    EXPECT_EQ(pr_follow_verdict(&picked, &err), status_failed);
    EXPECT_STR_EQ(pr_error_text(&err), STR("CI did not pass: a blocked, f failure"));
    EXPECT(pr_is_need(STR("__namespace.abc.pcs"), STR("pcs")));
    EXPECT(!pr_is_need(STR("xpcs"), STR("pcs")));
    pr_jobs_drop(&picked);
    forgejo_list_drop(&forgejo_job_decl, &all);
}
