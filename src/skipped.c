// Why a skipped job was skipped (skipped.go). A skipped job has no log: Forgejo decided from its
// workflow not to run it. What says why is in that workflow, which Forgejo doesn't hand back with
// the job, so the reason reads the file Forgejo read when it made the run.
//
// Go walks the workflow's jobs as a map, in no set order; this walks them in the file's order.
// Where two jobs' names match a listed job equally well, or two jobs call shared workflows, Go's
// answer is its map's order and this one's is the file's.
#include "internal.h"

#include "base/dates.h"

#include <string.h>

// One workflow file at the commit a run read it from.
struct pr_workflow_source {
    struct buf repo;
    struct buf sha;
    struct buf path;
};

static void pr_source_init(struct pr_workflow_source *s) {
    buf_init(&s->repo, alloc_heap());
    buf_init(&s->sha, alloc_heap());
    buf_init(&s->path, alloc_heap());
}

static void pr_source_drop(struct pr_workflow_source *s) {
    buf_drop(&s->repo);
    buf_drop(&s->sha);
    buf_drop(&s->path);
}

static bool pr_source_eq(const struct pr_workflow_source *a, const struct pr_workflow_source *b) {
    return str_eq(buf_str(&a->repo), buf_str(&b->repo)) && str_eq(buf_str(&a->sha), buf_str(&b->sha)) &&
           str_eq(buf_str(&a->path), buf_str(&b->path));
}

// A run read, and a file read and parsed, kept for the reader's life.
struct pr_skip_run {
    int64_t index;
    struct forgejo_run run;
};

struct pr_skip_file {
    struct pr_workflow_source src;
    struct pr_workflow doc;
};

void pr_skip_reader_init(struct pr_skip_reader *r, struct forgejo_client *c) {
    *r = (struct pr_skip_reader){.c = c};
}

void pr_skip_reader_drop(struct pr_skip_reader *r) {
    for (size_t i = 0; i < r->run_count; i++) {
        decl_drop(&forgejo_run_decl, &r->runs[i].run);
    }
    if (r->runs != nullptr) {
        ALLOC_DROP(alloc_heap(), r->runs, r->run_cap);
    }
    for (size_t i = 0; i < r->file_count; i++) {
        pr_source_drop(&r->files[i].src);
        pr_workflow_drop(&r->files[i].doc);
    }
    if (r->files != nullptr) {
        ALLOC_DROP(alloc_heap(), r->files, r->file_cap);
    }
    *r = (struct pr_skip_reader){0};
}

// An if: as one line, without the ${{ }} it may be written in, appended.
void pr_condition(str raw, struct buf *out) {
    struct buf one;
    buf_init(&one, alloc_heap());
    bool space = false;
    for (size_t i = 0; i < raw.len; i++) {
        char c = raw.ptr[i];
        if (c == '\t' || c == '\n' || c == '\f' || c == '\r' || c == ' ') {
            space = true;
            continue;
        }
        if (space) {
            buf_put_byte(&one, ' ');
            space = false;
        }
        buf_put_byte(&one, c);
    }
    if (space) {
        buf_put_byte(&one, ' ');
    }
    str cond = pr_trim(buf_str(&one));
    str inner;
    if (pr_strip_prefix(cond, STR("${{"), &inner) && pr_strip_suffix(inner, STR("}}"), &inner) &&
        !pr_contains(inner, STR("${{"))) {
        cond = pr_trim(inner);
    }
    buf_put(out, cond);
    buf_drop(&one);
}

static const char *pr_said(str status, struct buf *other) {
    if (str_eq(status, STR("failure"))) {
        return "failed";
    }
    if (str_eq(status, STR("cancelled"))) {
        return "was cancelled";
    }
    if (str_eq(status, STR("skipped"))) {
        return "was skipped";
    }
    buf_format(other, "is %.*s", (int)status.len, status.ptr);
    return nullptr;
}

void pr_str_list(const struct pr_workflow *doc, size_t node, struct forgejo_strings *out) {
    const struct pr_yaml_node *n = pr_workflow_node(doc, node);
    if (n->kind == pr_yaml_scalar) {
        struct buf *b = DECL_PUSH(*out, alloc_heap());
        *b = pr_buf_of(buf_str(&n->value));
    } else if (n->kind == pr_yaml_sequence) {
        for (size_t i = 0; i < n->content_len; i++) {
            struct buf *b = DECL_PUSH(*out, alloc_heap());
            *b = pr_buf_of(buf_str(&pr_workflow_node(doc, n->content[i])->value));
        }
    }
}

const struct pr_workflow_job *pr_find_job(const struct pr_workflow *doc, str listed) {
    const struct pr_workflow_job *best = nullptr;
    int64_t best_len = -1;
    for (size_t i = 0; i < doc->job_count; i++) {
        const struct pr_workflow_job *def = &doc->jobs[i];
        str name = def->name.len == 0 ? buf_str(&def->key) : buf_str(&def->name);
        str prefix = name;
        bool templated = false;
        size_t at = str_find(name, STR("${{"));
        if (at < name.len) {
            prefix = str_slice(name, 0, at);
            templated = true;
        }
        bool matches = str_eq(listed, name);
        str rest;
        if (!matches && pr_strip_prefix(listed, name, &rest)) {
            matches = str_starts_with(rest, STR(" ("));
        }
        if (templated) {
            // A name that is all expression says nothing to match on.
            matches = prefix.len > 0 && str_starts_with(listed, prefix);
        }
        if (matches && (int64_t)prefix.len > best_len) {
            best = def;
            best_len = (int64_t)prefix.len;
        }
    }
    return best == nullptr ? nullptr : pr_workflow_job(doc, buf_str(&best->key));
}

// How the jobs listed for the workflow job key ended: the worst, when a matrix lists several; ""
// when none is listed.
static str pr_need_status(const struct pr_workflow *doc, str key, const struct forgejo_job_list *all) {
    str status = STR("");
    for (size_t i = 0; i < all->len; i++) {
        const struct forgejo_job *j = &all->items[i];
        const struct pr_workflow_job *f = pr_find_job(doc, buf_str(&j->name));
        if (f != nullptr && str_eq(buf_str(&f->key), key) && (status.len == 0 || str_eq(status, STR("success")))) {
            status = buf_str(&j->status);
        }
    }
    return status;
}

// Go's ^[0-9a-f]{40}([0-9a-f]{24})?$.
static bool pr_object_sha(str s) {
    if (s.len != 40 && s.len != 64) {
        return false;
    }
    for (size_t i = 0; i < s.len; i++) {
        char c = s.ptr[i];
        if (!((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f'))) {
            return false;
        }
    }
    return true;
}

#define PR_COMMIT_ENTRY(X) X(string, sha, "sha", .flags = DECL_DEFAULT) X(record(forgejo_commit_detail), commit, "commit", .flags = DECL_DEFAULT)
DECL_RECORD(pr_commit_entry, PR_COMMIT_ENTRY);
DECL_DESCRIBE(pr_commit_entry, PR_COMMIT_ENTRY, .null_empty = true);
FORGEJO_LIST(pr_commit_entry);

// The last commit on ref to change path no later than created, appended to out.
STATUS static enum status pr_commit_as_of(struct forgejo_client *c, str repo, str ref, str path, str created,
                                          struct buf *out, struct pr_error *err) {
    if (pr_object_sha(ref)) {
        buf_put(out, ref);
        return status_ok;
    }
    struct date_moment at;
    if (!date_rfc3339_parse(created, &at)) {
        struct buf q;
        buf_init(&q, alloc_heap());
        pr_quote(created, &q);
        // Go's time.ParseError, as it words an empty or unreadable stamp.
        struct buf qe;
        buf_init(&qe, alloc_heap());
        pr_quote(created, &qe);
        pr_fail(err, pr_other,
                "the run's creation time %.*s: parsing time %.*s as \"2006-01-02T15:04:05Z07:00\": cannot parse %.*s "
                "as \"2006\"",
                (int)q.len, q.ptr, (int)qe.len, qe.ptr, (int)qe.len, qe.ptr);
        buf_drop(&qe);
        buf_drop(&q);
        return status_failed;
    }
    // Go's url.Values.Encode: sorted by key.
    struct buf p;
    buf_init(&p, alloc_heap());
    buf_format(&p, "/repos/%.*s/commits?files=false&limit=50&path=", (int)repo.len, repo.ptr);
    forgejo_query_escape(path, &p);
    buf_put(&p, STR("&sha="));
    forgejo_query_escape(ref, &p);
    buf_put(&p, STR("&stat=false&verification=false"));
    struct pr_commit_entry_list commits = {0};
    struct forgejo_error ferr;
    enum status s = forgejo_get_list(c, buf_str(&p), &pr_commit_entry_decl, &commits, &ferr);
    buf_drop(&p);
    if (s != status_ok) {
        pr_fail_forgejo(err, &ferr);
        forgejo_list_drop(&pr_commit_entry_decl, &commits);
        return status_failed;
    }
    bool found = false;
    for (size_t i = 0; i < commits.len && !found; i++) {
        struct date_moment when;
        if (date_rfc3339_parse(buf_str(&commits.items[i].commit.committer.date), &when) &&
            (when.unix < at.unix || (when.unix == at.unix && when.nanos <= at.nanos))) {
            buf_put(out, buf_str(&commits.items[i].sha));
            found = true;
        }
    }
    forgejo_list_drop(&pr_commit_entry_decl, &commits);
    if (!found) {
        pr_fail(err, pr_other, "no commit of %.*s on %.*s in %.*s is from before the run", (int)path.len, path.ptr,
                (int)ref.len, ref.ptr, (int)repo.len, repo.ptr);
        return status_failed;
    }
    return status_ok;
}

#define PR_VARIABLE(X) X(string, data, "data", .flags = DECL_DEFAULT)
DECL_RECORD(pr_variable, PR_VARIABLE);
DECL_DESCRIBE(pr_variable, PR_VARIABLE, .null_empty = true);

// The branch of the suites a repository runs: its CI_SUITES_REF variable, or main; appended.
STATUS static enum status pr_suites_ref(struct forgejo_client *c, str repo, struct buf *out, struct pr_error *err) {
    struct buf p;
    buf_init(&p, alloc_heap());
    buf_format(&p, "/repos/%.*s/actions/variables/CI_SUITES_REF", (int)repo.len, repo.ptr);
    struct pr_variable v = {0};
    struct forgejo_error ferr;
    enum status s = forgejo_get(c, buf_str(&p), &pr_variable_decl, &v, &ferr);
    buf_drop(&p);
    if (s != status_ok && ferr.kind != forgejo_not_found) {
        pr_fail_forgejo(err, &ferr);
    } else if (s != status_ok || pr_trim(buf_str(&v.data)).len == 0) {
        buf_put(out, STR("main"));
        s = status_ok;
    } else {
        buf_put(out, pr_trim(buf_str(&v.data)));
    }
    decl_drop(&pr_variable_decl, &v);
    return s;
}

// The file run was made from, into *src. A suite's (its ID has the suite's folder, like
// release/ci.yml) is pipeline-templates' at CI_SUITES_REF or main, as that branch stood when the
// run was made (Forgejo patch 0010); the repo's own is in it at the run's commit.
STATUS static enum status pr_run_workflow(struct forgejo_client *c, str repo, const struct forgejo_run *run,
                                          struct pr_workflow_source *src, struct pr_error *err) {
    str workflow = buf_str(&run->workflow);
    if (workflow.len == 0) {
        pr_fail(err, pr_other, "Forgejo names no workflow for the run");
        return status_failed;
    }
    if (pr_contains(workflow, STR("/"))) {
        struct buf ref;
        buf_init(&ref, alloc_heap());
        enum status s = pr_suites_ref(c, repo, &ref, err);
        if (s == status_ok) {
            buf_put(&src->repo, STR(PR_SUITES_REPO));
            buf_format(&src->path, "suites/%.*s", (int)workflow.len, workflow.ptr);
            s = pr_commit_as_of(c, STR(PR_SUITES_REPO), buf_str(&ref), buf_str(&src->path), buf_str(&run->created),
                                &src->sha, err);
        }
        buf_drop(&ref);
        return s;
    }
    static const char *const dirs[] = {".forgejo/workflows/", ".gitea/workflows/", ".github/workflows/"};
    struct buf data;
    buf_init(&data, alloc_heap());
    for (size_t i = 0; i < 3; i++) {
        pr_buf_set(&src->repo, repo);
        pr_buf_set(&src->sha, buf_str(&run->commit_sha));
        buf_clear(&src->path);
        buf_format(&src->path, "%s%.*s", dirs[i], (int)workflow.len, workflow.ptr);
        buf_clear(&data);
        struct forgejo_error ferr;
        if (forgejo_file(c, repo, buf_str(&src->sha), buf_str(&src->path), &data, &ferr) == status_ok) {
            buf_drop(&data);
            return status_ok;
        }
        if (ferr.kind != forgejo_not_found) {
            pr_fail_forgejo(err, &ferr);
            buf_drop(&data);
            return status_failed;
        }
    }
    buf_drop(&data);
    pr_fail(err, pr_other, "%.*s has no workflow %.*s at %.*s", (int)repo.len, repo.ptr, (int)workflow.len,
            workflow.ptr, (int)pr_short(buf_str(&run->commit_sha)).len, pr_short(buf_str(&run->commit_sha)).ptr);
    return status_failed;
}

// The file a uses: names, as it stood when the run was made, into *to.
STATUS static enum status pr_called_workflow(struct forgejo_client *c, const struct pr_workflow_source *from,
                                             str uses, str created, struct pr_workflow_source *to,
                                             struct pr_error *err) {
    str path;
    if (pr_strip_prefix(uses, STR("./"), &path)) {
        buf_put(&to->repo, buf_str(&from->repo));
        buf_put(&to->sha, buf_str(&from->sha));
        buf_put(&to->path, path);
        return status_ok;
    }
    str target;
    str ref;
    bool ok = pr_cut(uses, STR("@"), &target, &ref);
    // target split in at most three at '/'.
    str owner;
    str rest;
    str name;
    ok = ok && pr_cut(target, STR("/"), &owner, &rest) && pr_cut(rest, STR("/"), &name, &path);
    if (!ok) {
        pr_fail(err, pr_other, "can't read uses: %.*s", (int)uses.len, uses.ptr);
        return status_failed;
    }
    buf_format(&to->repo, "%.*s/%.*s", (int)owner.len, owner.ptr, (int)name.len, name.ptr);
    buf_put(&to->path, path);
    return pr_commit_as_of(c, buf_str(&to->repo), ref, path, created, &to->sha, err);
}

// The workflow src names, read once; a pointer into the reader's files.
STATUS static enum status pr_skip_workflow(struct pr_skip_reader *r, const struct pr_workflow_source *src,
                                           const struct pr_workflow **out, struct pr_error *err) {
    for (size_t i = 0; i < r->file_count; i++) {
        if (pr_source_eq(&r->files[i].src, src)) {
            *out = &r->files[i].doc;
            return status_ok;
        }
    }
    struct buf data;
    buf_init(&data, alloc_heap());
    struct forgejo_error ferr;
    if (forgejo_file(r->c, buf_str(&src->repo), buf_str(&src->sha), buf_str(&src->path), &data, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        buf_drop(&data);
        return status_failed;
    }
    struct pr_workflow doc;
    struct buf why;
    buf_init(&why, alloc_heap());
    bool ok = pr_workflow_read(buf_str(&data), &doc, &why);
    buf_drop(&data);
    if (!ok) {
        str sha = pr_short(buf_str(&src->sha));
        pr_fail(err, pr_other, "%.*s at %.*s: %.*s", (int)src->path.len, src->path.ptr, (int)sha.len, sha.ptr,
                (int)why.len, why.ptr);
        buf_drop(&why);
        pr_workflow_drop(&doc);
        return status_failed;
    }
    buf_drop(&why);
    if (r->file_count == r->file_cap) {
        size_t cap = r->file_cap == 0 ? 4 : r->file_cap * 2;
        r->files = r->files == nullptr ? ALLOC(alloc_heap(), struct pr_skip_file, cap)
                                       : ALLOC_RESIZE(alloc_heap(), r->files, r->file_cap, cap);
        r->file_cap = cap;
    }
    struct pr_skip_file *f = &r->files[r->file_count++];
    pr_source_init(&f->src);
    buf_put(&f->src.repo, buf_str(&src->repo));
    buf_put(&f->src.sha, buf_str(&src->sha));
    buf_put(&f->src.path, buf_str(&src->path));
    f->doc = doc;
    *out = &f->doc;
    return status_ok;
}

// The run numbered index in repo, read once.
STATUS static enum status pr_skip_run(struct pr_skip_reader *r, str repo, int64_t index,
                                      const struct forgejo_run **out, struct pr_error *err) {
    for (size_t i = 0; i < r->run_count; i++) {
        if (r->runs[i].index == index) {
            *out = &r->runs[i].run;
            return status_ok;
        }
    }
    struct forgejo_run run = {0};
    struct forgejo_error ferr;
    if (forgejo_run(r->c, repo, index, &run, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        decl_drop(&forgejo_run_decl, &run);
        return status_failed;
    }
    if (r->run_count == r->run_cap) {
        size_t cap = r->run_cap == 0 ? 4 : r->run_cap * 2;
        r->runs = r->runs == nullptr ? ALLOC(alloc_heap(), struct pr_skip_run, cap)
                                     : ALLOC_RESIZE(alloc_heap(), r->runs, r->run_cap, cap);
        r->run_cap = cap;
    }
    r->runs[r->run_count] = (struct pr_skip_run){.index = index, .run = run};
    *out = &r->runs[r->run_count++].run;
    return status_ok;
}

// The reason, appended to out; a pointer into the reader's runs and files may move as it reads, so
// each is looked up again where it is used.
STATUS static enum status pr_skip_read(struct pr_skip_reader *r, str repo, const struct forgejo_job *j,
                                       const struct forgejo_job_list *all, struct buf *out, struct pr_error *err) {
    int64_t index = 0;
    int64_t job = 0;
    if (!pr_job_url(buf_str(&j->html_url), &index, &job)) {
        struct buf q;
        buf_init(&q, alloc_heap());
        pr_quote(buf_str(&j->html_url), &q);
        pr_fail(err, pr_other, "%.*s names no run", (int)q.len, q.ptr);
        buf_drop(&q);
        return status_failed;
    }
    const struct forgejo_run *run = nullptr;
    if (pr_skip_run(r, repo, index, &run, err) != status_ok) {
        return status_failed;
    }
    struct buf created;
    buf_init(&created, alloc_heap());
    buf_put(&created, buf_str(&run->created));
    struct pr_workflow_source src;
    pr_source_init(&src);
    struct pr_workflow_source called;
    pr_source_init(&called);
    const struct pr_workflow *doc = nullptr;
    enum status s = pr_run_workflow(r->c, repo, run, &src, err);
    if (s == status_ok) {
        s = pr_skip_workflow(r, &src, &doc, err);
    }
    const struct pr_workflow_job *found = nullptr;
    if (s == status_ok) {
        found = pr_find_job(doc, buf_str(&j->name));
    }
    if (s == status_ok && found == nullptr) {
        // A job from a workflow another job calls (uses:) is listed under its own name. The
        // callers' uses are copied first: reading a file may move the doc.
        struct forgejo_strings callers = {0};
        for (size_t i = 0; i < doc->job_count; i++) {
            if (doc->jobs[i].uses.len > 0) {
                struct buf *b = DECL_PUSH(callers, alloc_heap());
                *b = pr_buf_of(buf_str(&doc->jobs[i].uses));
            }
        }
        for (size_t i = 0; i < callers.len && s == status_ok && found == nullptr; i++) {
            pr_source_drop(&called);
            pr_source_init(&called);
            s = pr_called_workflow(r->c, &src, buf_str(&callers.items[i]), buf_str(&created), &called, err);
            const struct pr_workflow *inner = nullptr;
            if (s == status_ok) {
                s = pr_skip_workflow(r, &called, &inner, err);
            }
            if (s == status_ok) {
                found = pr_find_job(inner, buf_str(&j->name));
                if (found != nullptr) {
                    doc = inner;
                }
            }
        }
        forgejo_list_drop(&decl_string, &callers);
        // The files read since may have moved the first doc: look it up again.
        if (s == status_ok && found == nullptr) {
            s = pr_skip_workflow(r, &src, &doc, err);
        }
    }
    if (s == status_ok && found == nullptr) {
        struct buf q;
        buf_init(&q, alloc_heap());
        pr_quote(buf_str(&j->name), &q);
        pr_fail(err, pr_other, "%.*s has no job named %.*s", (int)src.path.len, src.path.ptr, (int)q.len, q.ptr);
        buf_drop(&q);
        s = status_failed;
    }
    if (s == status_ok) {
        struct buf cond;
        buf_init(&cond, alloc_heap());
        pr_condition(buf_str(&pr_workflow_node(doc, found->if_node)->value), &cond);
        bool done = false;
        if (!pr_match(pr_pattern_status_check, buf_str(&cond), 0, nullptr, nullptr, nullptr)) {
            struct forgejo_strings needs = {0};
            pr_str_list(doc, found->needs, &needs);
            for (size_t i = 0; i < needs.len && !done; i++) {
                str need = buf_str(&needs.items[i]);
                str status = pr_need_status(doc, need, all);
                if (status.len > 0 && !str_eq(status, STR("success"))) {
                    struct buf other;
                    buf_init(&other, alloc_heap());
                    const char *said = pr_said(status, &other);
                    buf_format(out, "skipped: it needs %.*s, which ", (int)need.len, need.ptr);
                    buf_put(out, said != nullptr ? str_from(said) : buf_str(&other));
                    buf_drop(&other);
                    done = true;
                }
            }
            forgejo_list_drop(&decl_string, &needs);
        }
        if (!done && cond.len == 0) {
            buf_put(out, STR("skipped, though its workflow gives it no condition"));
        } else if (!done) {
            buf_format(out, "skipped: its condition was false: if: %.*s", (int)cond.len, cond.ptr);
        }
        buf_drop(&cond);
    }
    pr_source_drop(&called);
    pr_source_drop(&src);
    buf_drop(&created);
    return s;
}

void pr_skip_reason(struct pr_skip_reader *r, str repo, const struct forgejo_job *j,
                    const struct forgejo_job_list *all, struct buf *out) {
    struct buf reason;
    buf_init(&reason, alloc_heap());
    struct pr_error err;
    if (pr_skip_read(r, repo, j, all, &reason, &err) == status_ok) {
        buf_put(out, buf_str(&reason));
    } else {
        str e = pr_error_text(&err);
        buf_format(out, "skipped by its workflow; reading the condition failed: %.*s", (int)e.len, e.ptr);
    }
    buf_drop(&reason);
}
