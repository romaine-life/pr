// Forgejo's CI load (ciload.go): the jobs waiting and running in each organization, the PRs in
// anvil's line, and the runners.
#include "internal.h"

// A list of records as forgejo-api's lists hold them, for the CI load's parts.
#define PR_LIST_OF(t)                                                                                              \
    struct {                                                                                                       \
        struct allocator *a;                                                                                       \
        struct t *items;                                                                                           \
        size_t len;                                                                                                \
        size_t cap;                                                                                                \
    }

// Go's url.PathUnescape: %XX decoded, + kept; false for a bad escape.
static int pr_hex(char ch) {
    if (ch >= '0' && ch <= '9') {
        return ch - '0';
    }
    if (ch >= 'a' && ch <= 'f') {
        return ch - 'a' + 10;
    }
    if (ch >= 'A' && ch <= 'F') {
        return ch - 'A' + 10;
    }
    return -1;
}

static bool pr_path_unescape(str s, struct buf *out) {
    for (size_t i = 0; i < s.len; i++) {
        if (s.ptr[i] != '%') {
            buf_put_byte(out, s.ptr[i]);
            continue;
        }
        int h = i + 1 < s.len ? pr_hex(s.ptr[i + 1]) : -1;
        int l = i + 2 < s.len ? pr_hex(s.ptr[i + 2]) : -1;
        if (h < 0 || l < 0) {
            return false;
        }
        buf_put_byte(out, (char)(h * 16 + l));
        i += 2;
    }
    return true;
}

// Go's url.Parse(raw).Path for the URLs Forgejo writes, appended; false for an error.
static bool pr_url_path(str raw, struct buf *out) {
    for (size_t i = 0; i < raw.len; i++) {
        unsigned char ch = (unsigned char)raw.ptr[i];
        if (ch < 0x20 || ch == 0x7f) {
            return false;
        }
    }
    str rest = raw;
    str after;
    pr_cut(rest, STR("#"), &rest, &after);
    pr_cut(rest, STR("?"), &rest, &after);
    size_t colon = str_find(rest, STR(":"));
    if (colon < rest.len && colon > 0) {
        bool scheme = (rest.ptr[0] >= 'a' && rest.ptr[0] <= 'z') || (rest.ptr[0] >= 'A' && rest.ptr[0] <= 'Z');
        for (size_t i = 1; i < colon && scheme; i++) {
            char ch = rest.ptr[i];
            scheme = (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '+' ||
                     ch == '-' || ch == '.';
        }
        if (scheme) {
            rest = str_slice(rest, colon + 1, rest.len);
        }
    }
    str host;
    if (pr_strip_prefix(rest, STR("//"), &host)) {
        size_t slash = str_find(host, STR("/"));
        rest = slash < host.len ? str_slice(host, slash, host.len) : STR("");
    }
    return pr_path_unescape(rest, out);
}

void pr_job_repo(str page, struct buf *out) {
    struct buf path;
    buf_init(&path, alloc_heap());
    if (pr_url_path(page, &path)) {
        str p = buf_str(&path);
        size_t from = 0;
        size_t to = p.len;
        while (from < to && p.ptr[from] == '/') {
            from++;
        }
        while (to > from && p.ptr[to - 1] == '/') {
            to--;
        }
        p = str_slice(p, from, to - from);
        str owner;
        str rest;
        if (pr_cut(p, STR("/"), &owner, &rest)) {
            str name;
            str more;
            pr_cut(rest, STR("/"), &name, &more);
            buf_format(out, "%.*s/%.*s", (int)owner.len, owner.ptr, (int)name.len, name.ptr);
        }
    }
    buf_drop(&path);
}

// The place held knew for the PR at url, 0 for none.
static int64_t pr_known_place(const struct sproto_ci_load *held, str url) {
    for (size_t i = 0; i < held->queue.len; i++) {
        if (str_eq(buf_str(&held->queue.items[i].url), url)) {
            return held->queue.items[i].since;
        }
    }
    return 0;
}

enum status pr_read_ci_load(struct forgejo_client *c, const struct sproto_ci_load *held, int64_t now,
                            struct sproto_ci_load *out, struct pr_error *err) {
    *out = (struct sproto_ci_load){0};
    struct forgejo_strings orgs = {0};
    PR_LIST_OF(sproto_ci_job) jobs = {0};
    PR_LIST_OF(sproto_queued_pr) queue = {0};
    struct forgejo_issue_list issues = {0};
    struct forgejo_error ferr;
    enum status st = forgejo_orgs(c, &orgs, &ferr);
    for (size_t o = 0; o < orgs.len && st == status_ok; o++) {
        struct forgejo_runner_job_list found = {0};
        st = forgejo_runner_jobs(c, buf_str(&orgs.items[o]), &found, &ferr);
        for (size_t i = 0; i < found.len && st == status_ok; i++) {
            struct forgejo_runner_job *j = &found.items[i];
            struct sproto_ci_job *k = DECL_PUSH(jobs, alloc_heap());
            k->id = j->id;
            buf_init(&k->repo, alloc_heap());
            pr_job_repo(buf_str(&j->html_url), &k->repo);
            k->name = j->name;
            k->status = j->status;
            k->runs_on.a = j->runs_on.a;
            k->runs_on.items = j->runs_on.items;
            k->runs_on.len = j->runs_on.len;
            k->runs_on.cap = j->runs_on.cap;
            k->url = j->html_url;
            j->name = (struct buf){0};
            j->status = (struct buf){0};
            j->html_url = (struct buf){0};
            j->runs_on.a = nullptr;
            j->runs_on.items = nullptr;
            j->runs_on.len = 0;
            j->runs_on.cap = 0;
        }
        forgejo_list_drop(&forgejo_runner_job_decl, &found);
    }
    if (st == status_ok) {
        st = forgejo_queued_prs(c, &issues, &ferr);
    }
    for (size_t i = 0; i < issues.len && st == status_ok; i++) {
        const struct forgejo_issue *is = &issues.items[i];
        if (is->pull_request.draft) {
            continue;
        }
        struct sproto_queued_pr *q = DECL_PUSH(queue, alloc_heap());
        q->repo = pr_buf_of(buf_str(&is->repository.full_name));
        q->number = is->number;
        q->title = pr_buf_of(buf_str(&is->title));
        q->url = pr_buf_of(buf_str(&is->html_url));
        q->since = pr_known_place(held, buf_str(&is->html_url));
        if (q->since == 0) {
            st = forgejo_queued_since(c, buf_str(&q->repo), q->number, &q->since, &ferr);
        }
    }
    if (st == status_ok) {
        sproto_ci_load_next(held, now, jobs.items, jobs.len, queue.items, queue.len, alloc_heap(), out);
    } else {
        pr_fail_forgejo(err, &ferr);
    }
    forgejo_list_drop(&forgejo_issue_decl, &issues);
    forgejo_list_drop(&sproto_queued_pr_decl, &queue);
    forgejo_list_drop(&sproto_ci_job_decl, &jobs);
    forgejo_list_drop(&decl_string, &orgs);
    return st;
}

enum status pr_read_queued(struct forgejo_client *c, str repo, int64_t number, int64_t known,
                           struct sproto_queued_pr *q, bool *queued, struct pr_error *err) {
    *q = (struct sproto_queued_pr){0};
    *queued = false;
    struct forgejo_pr p = {0};
    struct forgejo_error ferr;
    if (forgejo_pr(c, repo, number, &p, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        decl_drop(&forgejo_pr_decl, &p);
        return status_failed;
    }
    bool labelled = false;
    for (size_t i = 0; i < p.labels.len && !labelled; i++) {
        labelled = forgejo_is_queue_label(buf_str(&p.labels.items[i].name));
    }
    q->repo = pr_buf_of(repo);
    q->number = number;
    q->url = pr_buf_of(buf_str(&p.html_url));
    q->title = pr_buf_of(STR(""));
    enum status st = status_ok;
    if (labelled && str_eq(buf_str(&p.state), STR("open")) && !p.merged && !pr_is_draft(&p)) {
        pr_buf_set(&q->title, buf_str(&p.title));
        q->since = known;
        if (q->since == 0 && forgejo_queued_since(c, repo, number, &q->since, &ferr) != status_ok) {
            q->since = 0;
            pr_fail_forgejo(err, &ferr);
            st = status_failed;
        }
        *queued = st == status_ok;
    }
    decl_drop(&forgejo_pr_decl, &p);
    return st;
}

enum status pr_read_runners(struct forgejo_client *c, struct pr_ci_runners *out, struct pr_error *err) {
    struct forgejo_strings orgs = {0};
    struct forgejo_error ferr;
    enum status st = forgejo_orgs(c, &orgs, &ferr);
    PR_LIST_OF(forgejo_runner) seen = {0};
    for (size_t o = 0; o < orgs.len && st == status_ok; o++) {
        struct forgejo_runner_list found = {0};
        st = forgejo_org_runners(c, buf_str(&orgs.items[o]), &found, &ferr);
        for (size_t i = 0; i < found.len && st == status_ok; i++) {
            struct forgejo_runner *r = &found.items[i];
            bool again = false;
            for (size_t k = 0; k < seen.len && !again; k++) {
                again = seen.items[k].id == r->id;
            }
            if (again) {
                continue;
            }
            DECL_PUSH(seen, alloc_heap())->id = r->id;
            struct sproto_ci_runner *n = DECL_PUSH(*out, alloc_heap());
            n->name = r->name;
            n->status = r->status;
            n->labels.a = r->labels.a;
            n->labels.items = r->labels.items;
            n->labels.len = r->labels.len;
            n->labels.cap = r->labels.cap;
            r->name = (struct buf){0};
            r->status = (struct buf){0};
            r->labels.a = nullptr;
            r->labels.items = nullptr;
            r->labels.len = 0;
            r->labels.cap = 0;
        }
        forgejo_list_drop(&forgejo_runner_decl, &found);
    }
    if (st != status_ok) {
        pr_fail_forgejo(err, &ferr);
    }
    forgejo_list_drop(&forgejo_runner_decl, &seen);
    forgejo_list_drop(&decl_string, &orgs);
    return st;
}
