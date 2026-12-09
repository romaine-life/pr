// The strip's record of a pull request (note.go): what a read of it found, sent to strip-owner.
#include "internal.h"

void pr_current_session(struct buf *out) {
    struct buf v;
    buf_init(&v, alloc_heap());
    if (platform_env(platform_env_claude_session, &v)) {
        buf_put(out, buf_str(&v));
    }
    buf_drop(&v);
}

// Sends the record: read (what the read found beyond the state, owned by the caller) with the
// PR's own fields set here.
enum status pr_record(struct forgejo_client *c, const struct pr_ref *r, str state, str detail,
                                    str title, str url, struct sproto_note *read, struct pr_error *err) {
    struct forgejo_pr p = {0};
    if (title.len == 0 || url.len == 0) {
        struct forgejo_error ferr;
        if (forgejo_pr(c, buf_str(&r->repo), r->number, &p, &ferr) != status_ok) {
            pr_fail_forgejo(err, &ferr);
            decl_drop(&forgejo_pr_decl, &p);
            return status_failed;
        }
        title = buf_str(&p.title);
        url = buf_str(&p.html_url);
    }
    pr_buf_set(&read->host, STR(FORGEJO_HOST));
    pr_buf_set(&read->repo, buf_str(&r->repo));
    read->number = r->number;
    pr_buf_set(&read->title, title);
    pr_buf_set(&read->url, url);
    pr_buf_set(&read->state, state);
    pr_buf_set(&read->detail, detail);
    read->updated = pr_now_unix();
    pr_buf_set(&read->session, STR(""));
    pr_current_session(&read->session);
    pr_buf_set(&read->pane, STR(""));
    pr_session_pane(buf_str(&read->session), &read->pane);
    decl_drop(&forgejo_pr_decl, &p);

    struct buf params;
    buf_init(&params, alloc_heap());
    decl_json_write(&sproto_note_decl, read, decl_json_compact, &params);
    struct error e;
    enum status s = sproto_call(STR("note"), buf_str(&params), nullptr, nullptr, alloc_heap(), &e);
    buf_drop(&params);
    if (s != status_ok) {
        pr_fail_text(err, error_text(&e));
    }
    return s;
}

void pr_note_read(struct forgejo_client *c, const struct pr_ref *r, str state, str detail, str title, str url,
                  struct sproto_note *read) {
    struct pr_error err;
    if (pr_record(c, r, state, detail, title, url, read, &err) != status_ok) {
        struct buf name;
        buf_init(&name, alloc_heap());
        pr_ref_text(r, &name);
        str e = pr_error_text(&err);
        pr_say(pr_out_stderr(), "the strip didn't get %.*s: %.*s\n", (int)name.len, name.ptr, (int)e.len, e.ptr);
        buf_drop(&name);
    }
}

void pr_note(struct forgejo_client *c, const struct pr_ref *r, str state, str detail, str title, str url) {
    struct sproto_note read = {0};
    pr_note_read(c, r, state, detail, title, url, &read);
    decl_drop(&sproto_note_decl, &read);
}

enum status pr_changed(struct pr_error *err) {
    struct error e;
    if (sproto_call(STR("changed"), STR("null"), nullptr, nullptr, alloc_heap(), &e) != status_ok) {
        pr_fail_text(err, error_text(&e));
        return status_failed;
    }
    return status_ok;
}
