// Sets (MQ-27): status's SET section and the stop a set's failed test makes, against a stand-in
// Forgejo of pull requests, their links, statuses and topics (the Rust's sets_test.rs). Also the
// split of anvil's status from the CI's and how a PR is named.
#include "../src/internal.h"

#include <test_harness.h>
#include <stdio.h>

#include "platform/thread.h"
#include "server.h"

// ---- The stand-in

// GET paths (the query dropped) and their answers.
struct site {
    size_t count;
    struct buf paths[32];
    struct buf bodies[32];
};

static void site_set(struct site *s, str path, str body) {
    for (size_t i = 0; i < s->count; i++) {
        if (str_eq(buf_str(&s->paths[i]), path)) {
            pr_buf_set(&s->bodies[i], body);
            return;
        }
    }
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

// Answers each GET path from the site; a page past the first is empty, any other path a 404.
static void serve_site(void *ctx, size_t, const struct seen *req, struct conn *c) {
    const struct site *s = ctx;
    str target = buf_str(&req->target);
    str path = target;
    str query = STR("");
    pr_cut(target, STR("?"), &path, &query);
    pr_strip_prefix(path, STR("/api/v1"), &path);
    bool later_page = false;
    while (query.len > 0) {
        str kv;
        str more;
        pr_cut(query, STR("&"), &kv, &more);
        later_page = later_page || (str_starts_with(kv, STR("page=")) && !str_eq(kv, STR("page=1")));
        query = more;
    }
    for (size_t i = 0; i < s->count; i++) {
        if (!str_eq(buf_str(&s->paths[i]), path)) {
            continue;
        }
        str body = buf_str(&s->bodies[i]);
        if (later_page) {
            // The repository search pages its answer's data.
            body = str_starts_with(body, STR("{\"ok\"")) ? STR("{\"ok\":true,\"data\":[]}") : STR("[]");
        }
        server_reply(c, 200, body);
        return;
    }
    server_reply(c, 404, STR("{\"message\":\"not found\"}"));
}

static struct forgejo_client *client_of(struct server *srv) {
    char base[96];
    snprintf(base, sizeof base, "http://%s/api/v1", srv->addr);
    return forgejo_client_at(str_from(base), STR("t"), &(struct netclient_options){.no_retry = true});
}

static void pr_json(struct buf *out, const char *repo, int n, const char *sha, bool queued) {
    buf_format(out,
               "{\"number\":%d,\"title\":\"%s change\",\"state\":\"open\","
               "\"html_url\":\"https://forgejo.romaine.life/%s/pulls/%d\",\"created_at\":\"2026-12-05T10:00:00Z\","
               "\"labels\":%s,\"head\":{\"ref\":\"b\",\"sha\":\"%s\"},\"base\":{\"ref\":\"main\"}}",
               n, repo, repo, n, queued ? "[{\"id\":1,\"name\":\"anvil\"}]" : "[]", sha);
}

static void link_json(struct buf *out, const char *repo, int n) {
    buf_format(out,
               "[{\"number\":%d,\"state\":\"open\",\"title\":\"%s change\",\"repository\":{\"full_name\":\"%s\"},"
               "\"pull_request\":{\"merged\":false}}]",
               n, repo, repo);
}

// o/app#5 depends on o/lib#2, both carrying anvil-sets; app is in line, lib isn't handed over, and
// the set's test failed, which anvil writes on both heads.
static void set_site(struct site *s, const char *queue_desc) {
    *s = (struct site){0};
    struct buf b;
    buf_init(&b, alloc_heap());
    site_set(s, STR("/repos/o/app/topics"), STR("{\"topics\":[\"anvil-sets\"]}"));
    site_set(s, STR("/repos/o/lib/topics"), STR("{\"topics\":[\"anvil-sets\"]}"));
    pr_json(&b, "o/app", 5, "aaaaaaa1111", true);
    site_set(s, STR("/repos/o/app/pulls/5"), buf_str(&b));
    buf_clear(&b);
    pr_json(&b, "o/lib", 2, "bbbbbbb2222", false);
    site_set(s, STR("/repos/o/lib/pulls/2"), buf_str(&b));
    buf_clear(&b);
    link_json(&b, "o/lib", 2);
    site_set(s, STR("/repos/o/app/issues/5/dependencies"), buf_str(&b));
    // No repository carries anvil-cargo, so there is no world.
    site_set(s, STR("/repos/search"), STR("{\"ok\":true,\"data\":[]}"));
    site_set(s, STR("/repos/o/app/issues/5/blocks"), STR("[]"));
    site_set(s, STR("/repos/o/lib/issues/2/dependencies"), STR("[]"));
    buf_clear(&b);
    link_json(&b, "o/app", 5);
    site_set(s, STR("/repos/o/lib/issues/2/blocks"), buf_str(&b));
    buf_clear(&b);
    buf_format(&b,
               "{\"statuses\":[{\"context\":\"anvil / group\",\"status\":\"failure\",\"description\":\"the set's "
               "test\",\"created_at\":\"2026-12-05T11:00:00Z\"},{\"context\":\"anvil\",\"status\":\"failure\","
               "\"description\":\"%s\",\"created_at\":\"2026-12-05T11:00:00Z\"}]}",
               queue_desc);
    site_set(s, STR("/repos/o/app/commits/aaaaaaa1111/status"), buf_str(&b));
    site_set(s, STR("/repos/o/lib/commits/bbbbbbb2222/status"), buf_str(&b));
    site_set(s, STR("/repos/o/app/issues/5/timeline"), STR("[]"));
    site_set(s, STR("/repos/o/lib/issues/2/timeline"), STR("[]"));
    buf_drop(&b);
}

// The set section status writes for repo's PR n.
static void set_section(struct forgejo_client *c, str repo, int64_t n, struct buf *out) {
    struct forgejo_pr p = {0};
    struct forgejo_error ferr;
    CHECK_EQ(forgejo_pr(c, repo, n, &p, &ferr), status_ok);
    pr_set_lines(c, repo, &p, pr_out_buf(out));
    decl_drop(&forgejo_pr_decl, &p);
}

// ---- Tests

TEST(status_shows_the_set_its_members_and_its_test) {
    struct site s;
    set_site(&s, PR_SET_TEST_FAILED);
    struct server *srv = server_start(serve_site, &s);
    struct forgejo_client *c = client_of(srv);
    struct buf out;
    buf_init(&out, alloc_heap());
    set_section(c, STR("o/app"), 5, &out);
    EXPECT_STR_EQ(buf_str(&out),
                  STR("\nSET (2), lands as one from its root o/lib#2; its test is anvil / group on every head:\n"
                      "  o/lib#2 (root)  OPEN  head=bbbbbbb  not handed over  set's test: FAILURE  o/lib change\n"
                      "      anvil: failure, CI failed: anvil / group\n"
                      "  o/app#5 (on o/lib#2)  OPEN  head=aaaaaaa  in line  set's test: FAILURE  o/app change\n"
                      "      anvil: failure, CI failed: anvil / group\n"));
    buf_drop(&out);
    forgejo_client_free(c);
    server_stop(srv);
    site_drop(&s);
}

TEST(status_lists_links_of_a_repository_outside_sets) {
    struct site s;
    set_site(&s, PR_SET_TEST_FAILED);
    site_set(&s, STR("/repos/o/app/topics"), STR("{\"topics\":[]}"));
    struct server *srv = server_start(serve_site, &s);
    struct forgejo_client *c = client_of(srv);
    struct buf out;
    buf_init(&out, alloc_heap());
    set_section(c, STR("o/app"), 5, &out);
    EXPECT_STR_EQ(buf_str(&out), STR("\nLINKS (1), no set: o/app lacks anvil-sets, so each lands alone, Forgejo "
                                     "holding a PR until what it depends on lands or closes:\n"
                                     "  depends on o/lib#2  o/lib change\n"));
    buf_drop(&out);
    forgejo_client_free(c);
    server_stop(srv);
    site_drop(&s);
}

// set_site with o/lib in o/root's world (MQ-28): o/root carries anvil-cargo, declares a world and
// its Cargo.lock takes o/lib's crate; o/app is outside it.
static void world_site(struct site *s) {
    set_site(s, PR_SET_TEST_FAILED);
    site_set(s, STR("/repos/search"),
             STR("{\"ok\":true,\"data\":[{\"full_name\":\"o/root\",\"default_branch\":\"main\",\"archived\":false,"
                 "\"topics\":[\"anvil-cargo\"]}]}"));
    site_set(s, STR("/repos/o/root/raw/Cargo.toml"),
             STR("[package]\nname = \"root\"\n\n[package.metadata.anvil]\nworld = true\n"));
    site_set(s, STR("/repos/o/root/raw/Cargo.lock"),
             STR("version = 4\n\n[[package]]\nname = \"lib\"\nversion = \"0.1.0\"\nsource = "
                 "\"git+https://forgejo.romaine.life/o/lib?tag=v0.1.0#0123456\"\n"));
}

// A link across a world's edge joins no set (MQ-30, kb world-sets-whole-no-edge): read from
// either side, status shows no set and the link in anvil's words for it (MQ-31).
TEST(status_shows_a_link_across_a_world_edge_outside_the_set) {
    struct site s;
    world_site(&s);
    struct server *srv = server_start(serve_site, &s);
    struct forgejo_client *c = client_of(srv);
    struct {
        str repo;
        int64_t n;
        str want;
    } cases[] = {
        {STR("o/app"), 5,
         STR("\nSET: none\n  not in the set: o/app#5 depends on o/lib#2 across o/root's world edge: no companion, so "
             "Forgejo holds it until o/lib#2 lands or closes\n")},
        {STR("o/lib"), 2,
         STR("\nSET: none\n  not in the set: o/app#5, across o/root's world edge, depends on o/lib#2: no companion, "
             "so o/lib#2 lands without it\n")},
    };
    for (size_t i = 0; i < sizeof cases / sizeof cases[0]; i++) {
        struct buf out;
        buf_init(&out, alloc_heap());
        set_section(c, cases[i].repo, cases[i].n, &out);
        EXPECT_STR_EQ(buf_str(&out), cases[i].want);
        buf_drop(&out);
    }
    forgejo_client_free(c);
    server_stop(srv);
    site_drop(&s);
}

TEST(status_says_nothing_of_a_pull_request_without_links) {
    struct site s;
    set_site(&s, PR_SET_TEST_FAILED);
    site_set(&s, STR("/repos/o/app/issues/5/dependencies"), STR("[]"));
    struct server *srv = server_start(serve_site, &s);
    struct forgejo_client *c = client_of(srv);
    struct buf out;
    buf_init(&out, alloc_heap());
    set_section(c, STR("o/app"), 5, &out);
    EXPECT_STR_EQ(buf_str(&out), STR(""));
    buf_drop(&out);
    forgejo_client_free(c);
    server_stop(srv);
    site_drop(&s);
}

static struct pr_ref ref_of(str repo, int64_t n) {
    return (struct pr_ref){.repo = pr_buf_of(repo), .number = n};
}

// The set's test failing stops every member at once: the stop is the same notice from each, found
// on the root's head, naming the set root first.
TEST(a_set_test_failure_is_one_stop_for_the_whole_set) {
    struct site s;
    set_site(&s, PR_SET_TEST_FAILED);
    struct server *srv = server_start(serve_site, &s);
    struct forgejo_client *c = client_of(srv);
    struct pr_ref app = ref_of(STR("o/app"), 5);
    struct pr_ref lib = ref_of(STR("o/lib"), 2);
    struct pr_stop from_app;
    struct pr_stop from_lib;
    struct pr_error err;
    CHECK_EQ(pr_queue_stop(c, &app, &from_app, &err), status_ok);
    CHECK_EQ(pr_queue_stop(c, &lib, &from_lib, &err), status_ok);
    EXPECT_STR_EQ(buf_str(&from_app.problem), buf_str(&from_lib.problem));
    EXPECT_STR_EQ(buf_str(&from_app.head), buf_str(&from_lib.head));
    CHECK_EQ(from_app.set_count, 2);
    CHECK_EQ(from_lib.set_count, 2);
    EXPECT_STR_EQ(buf_str(&from_app.set[0].repo), STR("o/lib"));
    EXPECT_EQ(from_app.set[0].number, 2);
    EXPECT_STR_EQ(buf_str(&from_app.set[1].repo), STR("o/app"));
    EXPECT_EQ(from_app.set[1].number, 5);
    EXPECT_STR_EQ(buf_str(&from_lib.set[0].repo), STR("o/lib"));
    EXPECT_STR_EQ(buf_str(&from_lib.set[1].repo), STR("o/app"));
    EXPECT_STR_EQ(buf_str(&from_app.head), STR("bbbbbbb2222"));
    EXPECT(pr_contains(buf_str(&from_app.problem), STR("Set stopped")));
    EXPECT(pr_contains(buf_str(&from_app.problem), STR("o/app#5")));
    pr_stop_drop(&from_lib);
    pr_stop_drop(&from_app);
    pr_ref_drop(&lib);
    pr_ref_drop(&app);
    forgejo_client_free(c);
    server_stop(srv);
    site_drop(&s);
}

// A member's own stop (its own CI) is its own, as before sets.
TEST(a_members_own_failure_is_its_own_stop) {
    struct site s;
    set_site(&s, "CI failed: rust / test");
    struct server *srv = server_start(serve_site, &s);
    struct forgejo_client *c = client_of(srv);
    struct pr_ref app = ref_of(STR("o/app"), 5);
    struct pr_stop stop;
    struct pr_error err;
    CHECK_EQ(pr_queue_stop(c, &app, &stop, &err), status_ok);
    EXPECT_EQ(stop.set_count, 0);
    EXPECT_STR_EQ(buf_str(&stop.head), STR("aaaaaaa1111"));
    EXPECT(pr_contains(buf_str(&stop.problem), STR("Merge stopped")));
    pr_stop_drop(&stop);
    pr_ref_drop(&app);
    forgejo_client_free(c);
    server_stop(srv);
    site_drop(&s);
}

// While anvil switches (MQ-41), merge-queue's statuses and words count as anvil's.
TEST(merge_queues_statuses_count_while_anvil_switches) {
    EXPECT(pr_set_test_failed(STR(PR_SET_TEST_FAILED)));
    EXPECT(pr_set_test_failed(STR("CI failed: merge-queue / group")));
    EXPECT(!pr_set_test_failed(STR("CI failed: Suite go / check-test-linux")));
    struct forgejo_status_list all = {0};
    const char *contexts[][2] = {
        {"merge-queue", "2026-12-06T10:00:00Z"},
        {"anvil", "2026-12-06T11:00:00Z"},
        {"Suite go / scope (pull_request)", "2026-12-06T10:00:00Z"},
    };
    for (size_t i = 0; i < 3; i++) {
        struct forgejo_status *st = DECL_PUSH(all, alloc_heap());
        st->context = pr_buf_of(str_from(contexts[i][0]));
        st->status = pr_buf_of(STR("pending"));
        st->created = pr_buf_of(str_from(contexts[i][1]));
    }
    struct forgejo_status_list ci = {0};
    struct forgejo_status own = {0};
    bool has = false;
    pr_split_queue(&all, &ci, &own, &has);
    EXPECT_EQ(ci.len, 1);
    CHECK(has);
    EXPECT_STR_EQ(buf_str(&own.context), STR("anvil"));
    decl_drop(&forgejo_status_decl, &own);
    forgejo_list_drop(&forgejo_status_decl, &ci);
}

// Every PR is on the home Forgejo: a bare owner/repo names it, and a github.com one is refused.
TEST(a_bare_owner_repo_names_forgejo) {
    const char *forgejo[] = {"ix/kb", "romaine-life/anvil", "nelsong6/forgejo",
                             "https://forgejo.romaine.life/romaine-life/anvil"};
    for (size_t i = 0; i < sizeof forgejo / sizeof forgejo[0]; i++) {
        str args[] = {str_from(forgejo[i]), STR("3")};
        struct pr_ref r;
        size_t used = 0;
        struct pr_error err;
        CHECK_EQ(pr_parse_ref(args, 2, &r, &used, &err), status_ok);
        EXPECT_EQ(used, 2);
        EXPECT_EQ(r.number, 3);
        struct buf name;
        buf_init(&name, alloc_heap());
        pr_ref_text(&r, &name);
        EXPECT(str_starts_with(buf_str(&name), STR("forgejo.romaine.life/")));
        buf_drop(&name);
        pr_ref_drop(&r);
    }
    str github[] = {STR("https://github.com/romaine-life/anvil"), STR("3")};
    struct pr_ref r;
    size_t used = 0;
    struct pr_error err;
    EXPECT_EQ(pr_parse_ref(github, 2, &r, &used, &err), status_failed);
    pr_ref_drop(&r);
}

// The few patterns and hand-read texts the read's lines rest on.
TEST(a_reads_texts_are_the_gos) {
    EXPECT_EQ(pr_status_run(STR("/o/r/actions/runs/12/jobs/0")), 12);
    EXPECT_EQ(pr_status_run(STR("/o/r/actions/runs/12")), 12);
    EXPECT_EQ(pr_status_run(STR("/o/r/actions/runs/x/actions/runs/7")), 7);
    EXPECT_EQ(pr_status_run(STR("/o/r/actions/runs/12x")), -1);
    EXPECT_EQ(pr_took_seconds(STR("Successful in 1h2m3s")), 3723);
    EXPECT_EQ(pr_took_seconds(STR("Failing after 41s")), 0);
    EXPECT_EQ(pr_took_seconds(STR("Failing in 41s")), 41);
    struct buf b;
    buf_init(&b, alloc_heap());
    pr_check_name(STR("Suite go / scope (pull_request)"), &b);
    EXPECT_STR_EQ(buf_str(&b), STR("Suite go / scope"));
    buf_clear(&b);
    pr_job_repo(STR("https://forgejo.romaine.life/o/r/actions/runs/3/jobs/1"), &b);
    EXPECT_STR_EQ(buf_str(&b), STR("o/r"));
    buf_clear(&b);
    pr_job_repo(STR("https://forgejo.romaine.life/o"), &b);
    EXPECT_STR_EQ(buf_str(&b), STR(""));
    buf_clear(&b);
    pr_first_line(STR("one\ntwo"), &b);
    EXPECT_STR_EQ(buf_str(&b), STR("one"));
    buf_drop(&b);
    EXPECT(pr_match(pr_pattern_scanner, STR("Security / Trivy"), 0, nullptr, nullptr, nullptr));
    EXPECT(!pr_match(pr_pattern_scanner, STR("rust / test"), 0, nullptr, nullptr, nullptr));
    struct sproto_note n;
    str page[] = {STR("https://forgejo.romaine.life/romaine-life/at/commit/0123456789abcdef0123456789abcdef01234567")};
    CHECK(pr_parse_commit(page, 1, &n));
    EXPECT_STR_EQ(buf_str(&n.repo), STR("romaine-life/at"));
    EXPECT_STR_EQ(buf_str(&n.merge), STR("0123456789abcdef0123456789abcdef01234567"));
    decl_drop(&sproto_note_decl, &n);
    str short_page[] = {STR("https://forgejo.romaine.life/romaine-life/at/commit/0123456")};
    EXPECT(!pr_parse_commit(short_page, 1, &n));
    decl_drop(&sproto_note_decl, &n);
}
