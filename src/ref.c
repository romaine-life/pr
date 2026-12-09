// A pull request named on a command line (gh.rs's Ref and parse_ref), on the home Forgejo alone: a
// github.com address is refused (kb forgejo-only-github-ignored).
#include "internal.h"

void pr_ref_drop(struct pr_ref *r) {
    buf_drop(&r->repo);
    r->number = 0;
}

void pr_ref_text(const struct pr_ref *r, struct buf *out) {
    buf_format(out, FORGEJO_HOST "/%.*s#%lld", (int)r->repo.len, r->repo.ptr, (long long)r->number);
}

str pr_short(str sha) {
    return sha.len > 7 ? str_slice(sha, 0, 7) : sha;
}

// Go's ^[A-Za-z0-9._-]+$.
static bool pr_valid_name(str s) {
    if (s.len == 0) {
        return false;
    }
    for (size_t i = 0; i < s.len; i++) {
        char c = s.ptr[i];
        bool ok = (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '_' ||
                  c == '-';
        if (!ok) {
            return false;
        }
    }
    return true;
}

// A PR's page, https://forgejo.romaine.life/<owner>/<name>/pulls/<n> and anything after: its repo
// and number.
static bool pr_page(str s, str *repo, str *n) {
    str rest;
    if (!pr_strip_prefix(s, STR("https://" FORGEJO_HOST "/"), &rest)) {
        return false;
    }
    str owner;
    str after;
    if (!pr_cut(rest, STR("/"), &owner, &after) || owner.len == 0) {
        return false;
    }
    str name;
    str tail;
    if (!pr_cut(after, STR("/"), &name, &tail) || name.len == 0 || !pr_strip_prefix(tail, STR("pulls/"), &tail)) {
        return false;
    }
    size_t digits = 0;
    while (digits < tail.len && tail.ptr[digits] >= '0' && tail.ptr[digits] <= '9') {
        digits++;
    }
    if (digits == 0) {
        return false;
    }
    *repo = str_slice(rest, 0, owner.len + 1 + name.len);
    *n = str_slice(tail, 0, digits);
    return true;
}

// A repo as a command line names it: owner/name, with or without https://forgejo.romaine.life/
// before it and a / or .git after it.
static bool pr_repo_ref(str s, str *repo) {
    (void)pr_strip_prefix(s, STR("https://"), &s);
    (void)pr_strip_prefix(s, STR(FORGEJO_HOST "/"), &s);
    (void)pr_strip_suffix(s, STR("/"), &s);
    (void)pr_strip_suffix(s, STR(".git"), &s);
    str owner;
    str name;
    if (!pr_cut(s, STR("/"), &owner, &name) || !pr_valid_name(owner) || !pr_valid_name(name)) {
        return false;
    }
    *repo = s;
    return true;
}

enum status pr_parse_ref(const str *args, size_t count, struct pr_ref *r, size_t *used, struct pr_error *err) {
    buf_init(&r->repo, alloc_heap());
    r->number = 0;
    str repo;
    str n;
    if (count > 0 && pr_page(args[0], &repo, &n)) {
        buf_put(&r->repo, repo);
        r->number = pr_atoi(n);
        *used = 1;
        return status_ok;
    }
    if (count > 1 && pr_digits(args[1]) && pr_repo_ref(args[0], &repo)) {
        buf_put(&r->repo, repo);
        r->number = pr_atoi(args[1]);
        *used = 2;
        return status_ok;
    }
    pr_fail(err, pr_other, "expected <owner/repo> <number> | " FORGEJO_HOST "/<owner/repo> <number> | <PR URL>");
    return status_failed;
}

enum status pr_head_sha(const struct pr_ref *r, struct buf *out, struct pr_error *err) {
    struct forgejo_client *c = nullptr;
    if (pr_client(&c, err) != status_ok) {
        return status_failed;
    }
    struct forgejo_pr p = {0};
    struct forgejo_error ferr;
    enum status s = forgejo_pr(c, buf_str(&r->repo), r->number, &p, &ferr);
    if (s == status_ok) {
        buf_put(out, buf_str(&p.head.sha));
    } else {
        pr_fail_forgejo(err, &ferr);
    }
    decl_drop(&forgejo_pr_decl, &p);
    forgejo_client_free(c);
    return s;
}
