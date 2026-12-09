// Handing a PR over to land (land.go): anvil's label on Forgejo, the strip's land record, and
// owning or giving a PR.
#include "internal.h"

// The queue label's colour where hand makes it: a neutral grey, since it says nothing is wrong.
#define PR_QUEUE_COLOR "#bfbfbf"

const char pr_handed_off[] =
    "strip-owner wakes this session only for what stops the PR landing or delivering, or if it closes without "
    "landing. A clean landing doesn't wake it: strip-owner comments the release record on the work package the PR "
    "links and closes it once none of its PRs is in flight, so put this session's notes on the work package now, "
    "and where the release finishing means the work is done, end quietly. If this session has more to do once this "
    "PR lands, run `strip-owner continue <PR URL>` naming it: it is woken once every PR it named has landed, with "
    "their release records, and the work package stays open; a PR it didn't name lands without waking it.";

const char pr_given_landing[] =
    "a clean landing doesn't wake it: strip-owner comments the release record on the work package the PR links and "
    "closes it once none of its PRs is in flight, unless that session continues on it (strip-owner continue <PR "
    "URL>); a continue the giver chose doesn't go with the PR.";

enum status pr_hand(const struct pr_ref *r, struct pr_out w, struct pr_error *err) {
    if (pr_hand_over(r, err) != status_ok) {
        return status_failed;
    }
    pr_say_handed_off(w);
    return status_ok;
}

enum status pr_hand_over(const struct pr_ref *r, struct pr_error *err) {
    struct forgejo_client *c = nullptr;
    if (pr_client(&c, err) != status_ok) {
        return status_failed;
    }
    enum status s = pr_hand_on(c, r, err);
    forgejo_client_free(c);
    return s;
}

void pr_say_handed_off(struct pr_out w) {
    struct buf session;
    buf_init(&session, alloc_heap());
    pr_current_session(&session);
    if (session.len > 0) {
        pr_say(w, "%s\n", pr_handed_off);
    }
    buf_drop(&session);
}

enum status pr_default_branch(struct forgejo_client *c, str repo, struct buf *out, struct pr_error *err) {
    struct forgejo_error ferr;
    if (forgejo_default_branch(c, repo, out, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        return status_failed;
    }
    return status_ok;
}

// anvil's failure on p's head while it counts: written at or after the latest addition of the
// queue label, as anvil reads it. *found false for none; *out the caller's to drop.
STATUS static enum status pr_queue_failure(struct forgejo_client *c, const struct pr_ref *r,
                                           const struct forgejo_pr *p, struct forgejo_status *out, bool *found,
                                           struct pr_error *err) {
    *found = false;
    str repo = buf_str(&r->repo);
    struct forgejo_status_list all = {0};
    struct forgejo_status_list ci = {0};
    struct forgejo_error ferr;
    if (forgejo_statuses(c, repo, buf_str(&p->head.sha), &all, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        forgejo_list_drop(&forgejo_status_decl, &all);
        return status_failed;
    }
    bool has = false;
    pr_split_queue(&all, &ci, out, &has);
    forgejo_list_drop(&forgejo_status_decl, &ci);
    if (!has || !str_eq(buf_str(&out->status), STR("failure"))) {
        decl_drop(&forgejo_status_decl, out);
        return status_ok;
    }
    struct forgejo_timeline_event_list events = {0};
    if (forgejo_timeline(c, repo, r->number, &events, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        forgejo_list_drop(&forgejo_timeline_event_decl, &events);
        decl_drop(&forgejo_status_decl, out);
        return status_failed;
    }
    int64_t added = forgejo_unix(buf_str(&p->created));
    for (size_t i = 0; i < events.len; i++) {
        const struct forgejo_timeline_event *e = &events.items[i];
        if (str_eq(buf_str(&e->type), STR("label")) && str_eq(buf_str(&e->body), STR("1")) && e->label.some &&
            forgejo_is_queue_label(buf_str(&e->label.value.name))) {
            int64_t t = forgejo_unix(buf_str(&e->created));
            added = t > added ? t : added;
        }
    }
    forgejo_list_drop(&forgejo_timeline_event_decl, &events);
    if (forgejo_unix(buf_str(&out->created)) < added) {
        decl_drop(&forgejo_status_decl, out);
        return status_ok;
    }
    *found = true;
    return status_ok;
}

// Puts the queue label on p, making the label in the repo first where it has none. A PR already
// carrying it that anvil stopped has it taken off and put back, which asks anvil for a fresh look.
// One already in line keeps its place.
STATUS static enum status pr_enqueue(struct forgejo_client *c, const struct pr_ref *r, const struct forgejo_pr *p,
                                     struct pr_error *err) {
    str repo = buf_str(&r->repo);
    struct forgejo_error ferr;
    for (size_t i = 0; i < p->labels.len; i++) {
        const struct forgejo_label *l = &p->labels.items[i];
        if (!forgejo_is_queue_label(buf_str(&l->name))) {
            continue;
        }
        struct forgejo_status stopped = {0};
        bool found = false;
        if (pr_queue_failure(c, r, p, &stopped, &found, err) != status_ok) {
            return status_failed;
        }
        decl_drop(&forgejo_status_decl, &stopped);
        if (!found) {
            return status_ok;
        }
        if (forgejo_remove_label(c, repo, r->number, l->id, &ferr) != status_ok ||
            forgejo_add_label(c, repo, r->number, l->id, &ferr) != status_ok) {
            pr_fail_forgejo(err, &ferr);
            return status_failed;
        }
        return status_ok;
    }
    struct forgejo_label_list labels = {0};
    if (forgejo_labels(c, repo, &labels, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        forgejo_list_drop(&forgejo_label_decl, &labels);
        return status_failed;
    }
    int64_t id = 0;
    for (size_t i = 0; i < labels.len; i++) {
        if (str_eq(buf_str(&labels.items[i].name), STR(FORGEJO_QUEUE_LABEL))) {
            id = labels.items[i].id;
        }
    }
    forgejo_list_drop(&forgejo_label_decl, &labels);
    if (id == 0) {
        struct forgejo_label made = {0};
        enum status s = forgejo_create_label(c, repo, STR(FORGEJO_QUEUE_LABEL), STR(PR_QUEUE_COLOR),
                                             STR("anvil lands it once CI passes"), &made, &ferr);
        id = made.id;
        decl_drop(&forgejo_label_decl, &made);
        if (s != status_ok) {
            pr_fail_forgejo(err, &ferr);
            return status_failed;
        }
    }
    if (forgejo_add_label(c, repo, r->number, id, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        return status_failed;
    }
    return status_ok;
}

// The note naming r alone, with session; for land, own and give.
static void pr_bare_note(const struct pr_ref *r, struct sproto_note *n) {
    *n = (struct sproto_note){0};
    n->host = pr_buf_of(STR(FORGEJO_HOST));
    n->repo = pr_buf_of(buf_str(&r->repo));
    n->number = r->number;
}

enum status pr_hand_on(struct forgejo_client *c, const struct pr_ref *r, struct pr_error *err) {
    str repo = buf_str(&r->repo);
    struct forgejo_pr p = {0};
    struct forgejo_error ferr;
    struct buf def;
    buf_init(&def, alloc_heap());
    enum status st = status_failed;
    if (forgejo_pr(c, repo, r->number, &p, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        goto out;
    }
    if (pr_is_draft(&p)) {
        pr_fail(err, pr_other, "a draft isn't landed");
        goto out;
    }
    if (pr_default_branch(c, repo, &def, err) != status_ok) {
        goto out;
    }
    if (!str_eq(buf_str(&p.base.ref), buf_str(&def))) {
        pr_fail(err, pr_other, "stacked on %.*s, so it isn't landed", (int)p.base.ref.len, p.base.ref.ptr);
        goto out;
    }
    if (p.merged) {
        if (pr_refresh(r, false, err) != status_ok) {
            goto out;
        }
    } else {
        if (str_eq(pr_pr_state(&p), STR("OPEN")) && pr_enqueue(c, r, &p, err) != status_ok) {
            pr_wrap(err, "not in anvil: ");
            goto out;
        }
        struct sproto_note read = {0};
        enum status s = pr_record(c, r, STR("CI running"), STR("handed over"), buf_str(&p.title),
                                  buf_str(&p.html_url), &read, err);
        decl_drop(&sproto_note_decl, &read);
        if (s != status_ok) {
            goto out;
        }
    }
    struct sproto_note land;
    pr_bare_note(r, &land);
    buf_init(&land.session, alloc_heap());
    pr_current_session(&land.session);
    struct buf params;
    buf_init(&params, alloc_heap());
    decl_json_write(&sproto_note_decl, &land, decl_json_compact, &params);
    decl_drop(&sproto_note_decl, &land);
    bool listening = false;
    struct error e;
    enum status s = sproto_call(STR("land"), buf_str(&params), &decl_bool, &listening, alloc_heap(), &e);
    buf_drop(&params);
    if (s != status_ok) {
        pr_fail_text(err, error_text(&e));
        goto out;
    }
    if (!listening) {
        pr_fail(err, pr_other, "strip-owner isn't listening for Forgejo's events: no ntfy token on this PC");
        goto out;
    }
    struct buf label;
    buf_init(&label, alloc_heap());
    str base = pr_path_base(repo);
    buf_format(&label, "%s %.*s #%lld", p.merged ? "delivering" : "landing", (int)base.len, base.ptr,
               (long long)r->number);
    pr_show_hold(buf_str(&label));
    buf_drop(&label);
    st = status_ok;

out:
    buf_drop(&def);
    decl_drop(&forgejo_pr_decl, &p);
    return st;
}

bool pr_set_test_failed(str description) {
    str context;
    return pr_strip_prefix(description, STR("CI failed: "), &context) &&
           forgejo_is_queue_context(context, STR(PR_SET_TEST_CONTEXT));
}

void pr_stop_drop(struct pr_stop *s) {
    buf_drop(&s->problem);
    buf_drop(&s->head);
    for (size_t i = 0; i < s->set_count; i++) {
        pr_ref_drop(&s->set[i]);
    }
    if (s->set != nullptr) {
        ALLOC_DROP(alloc_heap(), s->set, s->set_count);
    }
    *s = (struct pr_stop){0};
}

static void pr_stop_init(struct pr_stop *s) {
    *s = (struct pr_stop){0};
    buf_init(&s->problem, alloc_heap());
    buf_init(&s->head, alloc_heap());
}

void pr_set_stop(const struct forgejo_set *set, const struct forgejo_status *stopped, struct pr_stop *out) {
    pr_stop_init(out);
    const struct forgejo_set_member *root = forgejo_set_root(set);
    const struct forgejo_set_member **order = ALLOC(alloc_heap(), const struct forgejo_set_member *, set->len);
    size_t count = 0;
    order[count++] = root;
    for (size_t i = 0; i < set->len; i++) {
        if (&set->items[i] != root) {
            order[count++] = &set->items[i];
        }
    }
    struct sproto_notice n;
    sproto_notice_new(&n, alloc_heap(), STR("Set stopped"), buf_str(&root->pr.title), buf_str(&root->pr.html_url));
    sproto_notice_text(&n, STR("anvil"), buf_str(&stopped->description));
    struct buf key;
    struct buf value;
    buf_init(&key, alloc_heap());
    buf_init(&value, alloc_heap());
    out->set = ALLOC_ZEROED(alloc_heap(), struct pr_ref, count);
    out->set_count = count;
    for (size_t i = 0; i < count; i++) {
        const struct forgejo_set_member *m = order[i];
        buf_clear(&key);
        buf_clear(&value);
        forgejo_set_member_id(m, &key);
        str sha = pr_short(buf_str(&m->pr.head.sha));
        buf_format(&value, "%.*s %.*s", (int)sha.len, sha.ptr, (int)m->pr.title.len, m->pr.title.ptr);
        sproto_notice_text(&n, buf_str(&key), buf_str(&value));
        out->set[i].repo = pr_buf_of(buf_str(&m->repo));
        out->set[i].number = m->pr.number;
    }
    buf_clear(&key);
    forgejo_set_member_id(root, &key);
    buf_clear(&value);
    buf_put(&value, STR("the set's test passing on a newer push of any of its pull requests, or "));
    sproto_code(STR("pull-request ready"), &value);
    buf_format(&value, " on %.*s after a fix made outside them", (int)key.len, key.ptr);
    sproto_notice_row(&n, STR("waiting for"), buf_str(&value));
    sproto_notice_write(&n, &out->problem);
    buf_put(&out->head, buf_str(&root->pr.head.sha));
    sproto_notice_drop(&n);
    buf_drop(&value);
    buf_drop(&key);
    ALLOC_DROP(alloc_heap(), order, set->len);
}

enum status pr_queue_stop(struct forgejo_client *c, const struct pr_ref *r, struct pr_stop *out,
                          struct pr_error *err) {
    pr_stop_init(out);
    str repo = buf_str(&r->repo);
    struct forgejo_pr p = {0};
    struct forgejo_error ferr;
    struct forgejo_status stopped = {0};
    bool found = false;
    enum status st = status_ok;
    if (forgejo_pr(c, repo, r->number, &p, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        st = status_failed;
        goto out;
    }
    if (!str_eq(pr_pr_state(&p), STR("OPEN"))) {
        goto out;
    }
    if (pr_queue_failure(c, r, &p, &stopped, &found, err) != status_ok) {
        st = status_failed;
        goto out;
    }
    if (!found) {
        goto out;
    }
    if (pr_set_test_failed(buf_str(&stopped.description))) {
        struct forgejo_set set = {0};
        struct forgejo_outside_links outside = {0};
        if (forgejo_set(c, repo, &p, &set, &outside, &ferr) != status_ok) {
            pr_fail_forgejo(err, &ferr);
            st = status_failed;
        } else if (set.len > 0) {
            pr_stop_drop(out);
            pr_set_stop(&set, &stopped, out);
        }
        forgejo_outside_links_drop(&outside);
        bool done = st != status_ok || set.len > 0;
        forgejo_set_drop(&set);
        if (done) {
            goto out;
        }
    }
    struct sproto_notice n;
    sproto_notice_new(&n, alloc_heap(), STR("Merge stopped"), buf_str(&p.title), buf_str(&p.html_url));
    sproto_notice_text(&n, STR("commit"), pr_short(buf_str(&p.head.sha)));
    sproto_notice_text(&n, STR("anvil"), buf_str(&stopped.description));
    struct buf value;
    buf_init(&value, alloc_heap());
    buf_put(&value, STR("CI passing on a newer push, or "));
    sproto_code(STR("pull-request ready"), &value);
    buf_put(&value, STR(" after a fix made outside the PR"));
    sproto_notice_row(&n, STR("waiting for"), buf_str(&value));
    sproto_notice_write(&n, &out->problem);
    buf_put(&out->head, buf_str(&p.head.sha));
    buf_drop(&value);
    sproto_notice_drop(&n);

out:
    decl_drop(&forgejo_status_decl, &stopped);
    decl_drop(&forgejo_pr_decl, &p);
    return st;
}

enum status pr_queue_problem(struct forgejo_client *c, const struct pr_ref *r, struct buf *problem,
                             struct buf *head, struct pr_error *err) {
    struct pr_stop s;
    enum status st = pr_queue_stop(c, r, &s, err);
    if (st == status_ok) {
        buf_put(problem, buf_str(&s.problem));
        buf_put(head, buf_str(&s.head));
    }
    pr_stop_drop(&s);
    return st;
}

// Sends method a request record of type t, its answer let go.
STATUS static enum status pr_call_discard(str method, const struct decl_type *t, const void *request,
                                          struct pr_error *err) {
    struct buf params;
    buf_init(&params, alloc_heap());
    decl_json_write(t, request, decl_json_compact, &params);
    struct error e;
    enum status s = sproto_call(method, buf_str(&params), nullptr, nullptr, alloc_heap(), &e);
    buf_drop(&params);
    if (s != status_ok) {
        pr_fail_text(err, error_text(&e));
    }
    return s;
}

enum status pr_own(const struct pr_ref *r, struct pr_error *err) {
    if (pr_refresh(r, false, err) != status_ok) {
        return status_failed;
    }
    struct sproto_own_request req = {0};
    pr_bare_note(r, &req.note);
    buf_init(&req.session, alloc_heap());
    pr_current_session(&req.session);
    enum status s = pr_call_discard(STR("own"), &sproto_own_request_decl, &req, err);
    decl_drop(&sproto_own_request_decl, &req);
    return s;
}

enum status pr_give(const struct pr_ref *r, str to, struct pr_error *err) {
    struct sproto_give_request req = {0};
    pr_bare_note(r, &req.note);
    buf_init(&req.from, alloc_heap());
    pr_current_session(&req.from);
    req.to = pr_buf_of(to);
    enum status s = pr_call_discard(STR("give"), &sproto_give_request_decl, &req, err);
    decl_drop(&sproto_give_request_decl, &req);
    return s;
}
