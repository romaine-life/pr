// A commit handed over (commit.go). A commit made straight to a Forgejo repo's default branch,
// with no PR before it, is handed over like a merged PR (AGT-55): strip-owner follows it from the
// run on the commit to delivered. Its record has no number; its merge commit is the commit.
#include "internal.h"

// Sends the note as method's request, its answer read as a bool into *answer when given.
STATUS static enum status pr_send_note(str method, const struct sproto_note *n, bool *answer, struct pr_error *err) {
    struct buf params;
    buf_init(&params, alloc_heap());
    decl_json_write(&sproto_note_decl, n, decl_json_compact, &params);
    struct error e;
    enum status s = sproto_call(method, buf_str(&params), answer != nullptr ? &decl_bool : nullptr, answer,
                                alloc_heap(), &e);
    buf_drop(&params);
    if (s != status_ok) {
        pr_fail_text(err, error_text(&e));
    }
    return s;
}

enum status pr_read_commit(struct forgejo_client *c, str repo, str sha, struct sproto_note *out,
                           struct pr_error *err) {
    *out = (struct sproto_note){0};
    struct forgejo_commit_info info = {0};
    struct forgejo_error ferr;
    if (forgejo_commit_of(c, repo, sha, &info, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        decl_drop(&forgejo_commit_info_decl, &info);
        return status_failed;
    }
    if (info.sha.len == 0) {
        pr_fail(err, pr_other, "%.*s has no commit %.*s", (int)repo.len, repo.ptr, (int)sha.len, sha.ptr);
        decl_drop(&forgejo_commit_info_decl, &info);
        return status_failed;
    }
    int64_t committed = pr_unix(buf_str(&info.commit.committer.date));
    str title;
    str rest;
    pr_cut(pr_trim(buf_str(&info.commit.message)), STR("\n"), &title, &rest);
    pr_merge_stages(c, repo, buf_str(&info.sha), committed, out);
    out->host = pr_buf_of(STR(FORGEJO_HOST));
    out->repo = pr_buf_of(repo);
    out->title = pr_buf_of(title);
    out->url = pr_buf_of(buf_str(&info.html_url));
    out->state = pr_buf_of(STR("merged"));
    out->detail = pr_buf_of(STR(""));
    str s7 = pr_short(buf_str(&info.sha));
    buf_format(&out->detail, "committed as %.*s", (int)s7.len, s7.ptr);
    out->head = pr_buf_of(buf_str(&info.sha));
    out->merged = committed;
    decl_drop(&forgejo_commit_info_decl, &info);
    return status_ok;
}

enum status pr_hand_commit(str repo, str sha, struct pr_error *err) {
    struct forgejo_client *c = nullptr;
    if (pr_client(&c, err) != status_ok) {
        return status_failed;
    }
    struct sproto_note n;
    enum status st = pr_read_commit(c, repo, sha, &n, err);
    forgejo_client_free(c);
    if (st != status_ok) {
        decl_drop(&sproto_note_decl, &n);
        return status_failed;
    }
    n.updated = pr_now_unix();
    pr_buf_set(&n.session, STR(""));
    pr_current_session(&n.session);
    pr_buf_set(&n.pane, STR(""));
    pr_session_pane(buf_str(&n.session), &n.pane);
    struct sproto_note land = {0};
    bool listening = false;
    if (pr_send_note(STR("note"), &n, nullptr, err) != status_ok) {
        st = status_failed;
    } else {
        land.host = pr_buf_of(buf_str(&n.host));
        land.repo = pr_buf_of(buf_str(&n.repo));
        land.merge = pr_buf_of(buf_str(&n.merge));
        land.session = pr_buf_of(buf_str(&n.session));
        st = pr_send_note(STR("land"), &land, &listening, err);
    }
    if (st == status_ok && !listening) {
        pr_fail(err, pr_other, "strip-owner isn't listening for Forgejo's events: no ntfy token on this PC");
        st = status_failed;
    }
    if (st == status_ok) {
        struct buf label;
        buf_init(&label, alloc_heap());
        str base = pr_path_base(repo);
        str s7 = pr_short(sha);
        buf_format(&label, "delivering %.*s %.*s", (int)base.len, base.ptr, (int)s7.len, s7.ptr);
        pr_show_hold(buf_str(&label));
        buf_drop(&label);
    }
    decl_drop(&sproto_note_decl, &land);
    decl_drop(&sproto_note_decl, &n);
    return st;
}

enum status pr_refresh_commit(const struct sproto_note *n, struct pr_error *err) {
    struct forgejo_client *c = nullptr;
    if (pr_client(&c, err) != status_ok) {
        return status_failed;
    }
    struct sproto_note read;
    enum status st = pr_read_commit(c, buf_str(&n->repo), buf_str(&n->merge), &read, err);
    forgejo_client_free(c);
    if (st == status_ok) {
        read.updated = pr_now_unix();
        st = pr_send_note(STR("note"), &read, nullptr, err);
    }
    decl_drop(&sproto_note_decl, &read);
    return st;
}

// Whether s is 40 lowercase hex digits.
static bool pr_full_sha(str s) {
    if (s.len != 40) {
        return false;
    }
    for (size_t i = 0; i < s.len; i++) {
        char ch = s.ptr[i];
        if (!((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f'))) {
            return false;
        }
    }
    return true;
}

bool pr_parse_commit(const str *args, size_t count, struct sproto_note *out) {
    *out = (struct sproto_note){0};
    if (count == 0) {
        return false;
    }
    // ^https://<host>/([^/]+/[^/]+)/commit/([0-9a-f]{40})$
    str rest;
    if (!pr_strip_prefix(args[0], STR("https://" FORGEJO_HOST "/"), &rest)) {
        return false;
    }
    str owner;
    str after;
    if (!pr_cut(rest, STR("/"), &owner, &after) || owner.len == 0) {
        return false;
    }
    str name;
    str tail;
    if (!pr_cut(after, STR("/"), &name, &tail) || name.len == 0) {
        return false;
    }
    str sha;
    if (!pr_strip_prefix(tail, STR("commit/"), &sha) || !pr_full_sha(sha)) {
        return false;
    }
    out->host = pr_buf_of(STR(FORGEJO_HOST));
    out->repo = pr_buf_of(str_slice(rest, 0, owner.len + 1 + name.len));
    out->merge = pr_buf_of(sha);
    out->url = pr_buf_of(args[0]);
    return true;
}
