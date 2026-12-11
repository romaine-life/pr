// Where a release runs (deliver.go): what the home cluster's Argo CD apps built from a repo run of it
// (AGENT-234), and what the repo's applier applied where it runs (AHT-177).
#include "internal.h"

// Where the web-app suite publishes a web-image repo's image.
#define PR_WEB_REGISTRY "romainecr.azurecr.io"
// homesvc on the NAS, which applies each push to the default branch of a repo carrying the nas topic
// (AHT-177).
#define PR_NAS_APPLIER "homesvc/nas"
// homesvc's own repo: homesvc updates itself on the NAS from its release, and reports that as an
// apply whose commit is the release's (AHT-177, AHT-254, ORD-78).
#define PR_HOMESVC_REPO "ix/homesvc"

// An image an app built from t's repo may run, and the release it should run it at or later, ""
// when that isn't known.
struct pr_image {
    struct buf name;
    struct buf release;
};

static bool pr_is_version_tag(str s) {
    return pr_match(pr_pattern_version_tag, s, 0, nullptr, nullptr, nullptr);
}

static bool pr_is_commit_tag(str s) {
    return pr_match(pr_pattern_commit_tag, s, 0, nullptr, nullptr, nullptr);
}

// The images t's repo publishes, each named after it: the cluster-service suite's on Forgejo's
// registry (PIPT-30) and the web-app suite's on ACR (ROLAT-6). A release whose image inputs are
// unchanged carries the image it last built on, and says so in its image.txt (AGT-35).
STATUS static enum status pr_images(const struct pr_look *l, const struct sproto_target *t, struct pr_image out[2],
                                    struct pr_error *err) {
    struct buf pin;
    buf_init(&pin, alloc_heap());
    struct forgejo_error ferr;
    if (t->tag.len > 0 &&
        forgejo_release_file(l->forge, buf_str(&t->repo), buf_str(&t->tag), STR("image.txt"), &pin, &ferr) !=
            status_ok) {
        pr_fail_forgejo(err, &ferr);
        buf_clear(&pin);
        if (!pr_not_found(err)) {
            buf_drop(&pin);
            return status_failed;
        }
    }
    struct cluster_app pinned = {0};
    pinned.images.some = true;
    *DECL_PUSH(pinned.images.value, alloc_heap()) = pr_buf_of(pr_trim(buf_str(&pin)));
    buf_drop(&pin);
    for (size_t i = 0; i < 2; i++) {
        buf_init(&out[i].name, alloc_heap());
        if (i == 0) {
            buf_format(&out[i].name, "%s/%.*s", FORGEJO_HOST, (int)t->repo.len, t->repo.ptr);
        } else {
            str base = pr_path_base(buf_str(&t->repo));
            buf_format(&out[i].name, "%s/%.*s", PR_WEB_REGISTRY, (int)base.len, base.ptr);
        }
        str tag = cluster_app_tag(&pinned, buf_str(&out[i].name));
        out[i].release = pr_buf_of(pr_is_version_tag(tag) ? tag : buf_str(&t->tag));
    }
    cluster_app_drop(&pinned);
    return status_ok;
}

static void pr_images_drop(struct pr_image images[2]) {
    for (size_t i = 0; i < 2; i++) {
        buf_drop(&images[i].name);
        buf_drop(&images[i].release);
    }
}

// The commit that carries the change into t's repo, appended: the merge commit in the PR's own, the
// release's commit in a repo that took it up.
STATUS static enum status pr_change(const struct pr_look *l, const struct sproto_note *n,
                                    const struct sproto_target *t, struct buf *out, struct pr_error *err) {
    if (t->needs.len == 0) {
        buf_put(out, buf_str(&n->merge));
        return status_ok;
    }
    struct forgejo_release_list releases = {0};
    struct forgejo_error ferr;
    if (forgejo_releases(l->forge, buf_str(&t->repo), &releases, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        forgejo_list_drop(&forgejo_release_decl, &releases);
        return status_failed;
    }
    for (size_t i = 0; i < releases.len; i++) {
        if (str_eq(buf_str(&releases.items[i].tag), buf_str(&t->tag))) {
            buf_put(out, buf_str(&releases.items[i].commit));
            break;
        }
    }
    forgejo_list_drop(&forgejo_release_decl, &releases);
    return status_ok;
}

// Whether ref, a commit of repo, holds want, the change's commit; any does where that commit isn't
// known.
STATUS static enum status pr_holds(const struct pr_look *l, str repo, str ref, str want, bool *out,
                                   struct pr_error *err) {
    *out = want.len == 0 || (ref.len > 0 && str_eq(ref, want));
    if (*out || ref.len == 0) {
        return status_ok;
    }
    struct forgejo_error ferr;
    if (forgejo_contains(l->forge, repo, ref, want, out, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        return status_failed;
    }
    return status_ok;
}

// What an app's notice of a problem says, headed head: its app, commit and Argo CD's first line,
// with what it waits for. Appended.
static void pr_app_notice(const struct sproto_note *n, const struct cluster_app *a, str head, str commit, str health,
                          str said, str waiting, struct buf *out) {
    struct sproto_notice x;
    sproto_notice_new(&x, alloc_heap(), head, buf_str(&n->title), buf_str(&n->url));
    sproto_notice_text(&x, STR("app"), buf_str(&a->name));
    sproto_notice_text(&x, STR("commit"), pr_short(commit));
    if (health.len > 0) {
        sproto_notice_text(&x, STR("health"), health);
    }
    struct buf line;
    buf_init(&line, alloc_heap());
    pr_first_line(said, &line);
    sproto_notice_text(&x, STR("Argo CD"), buf_str(&line));
    sproto_notice_row(&x, STR("waiting for"), waiting);
    sproto_notice_write(&x, out);
    sproto_notice_drop(&x);
    buf_drop(&line);
}

// What an image r the app a runs still waits for, where the image is one of t's repo's components:
// its tag, prefixed with the image's name, is a tag of the repo (AHT-148). Appended to wait.
STATUS static enum status pr_component(const struct pr_look *l, const struct sproto_target *t,
                                       const struct cluster_app *a, str r, str want, struct buf *wait,
                                       struct pr_error *err) {
    str image = r;
    str digest;
    pr_cut(r, STR("@"), &image, &digest);
    str rest;
    str name;
    str tag;
    if (!pr_strip_prefix(image, STR(FORGEJO_HOST "/"), &rest) || !pr_cut(rest, STR(":"), &name, &tag)) {
        return status_ok;
    }
    struct buf dir;
    buf_init(&dir, alloc_heap());
    struct buf own;
    buf_init(&own, alloc_heap());
    pr_path_dir(name, &dir);
    pr_path_dir(buf_str(&t->repo), &own);
    bool other = !str_eq(buf_str(&dir), buf_str(&own)) || !pr_is_version_tag(tag);
    buf_drop(&own);
    buf_drop(&dir);
    if (other) {
        return status_ok;
    }
    str base = pr_path_base(name);
    str repo = buf_str(&t->repo);
    struct forgejo_tag_list tags = {0};
    struct forgejo_error ferr;
    if (forgejo_tags(l->forge, repo, &tags, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        forgejo_list_drop(&forgejo_tag_decl, &tags);
        return status_failed;
    }
    struct buf prefix;
    buf_init(&prefix, alloc_heap());
    buf_format(&prefix, "%.*s-", (int)base.len, base.ptr);
    str running = STR("");
    str newest = STR("");
    for (size_t i = 0; i < tags.len; i++) {
        str version;
        if (!pr_strip_prefix(buf_str(&tags.items[i].name), buf_str(&prefix), &version) || !pr_is_version_tag(version)) {
            continue;
        }
        if (newest.len == 0) {
            newest = buf_str(&tags.items[i].commit.sha);
        }
        if (str_eq(version, tag)) {
            running = buf_str(&tags.items[i].commit.sha);
        }
    }
    bool newest_holds = false;
    bool running_holds = false;
    enum status s = status_ok;
    if (running.len > 0) {
        s = pr_holds(l, repo, newest, want, &newest_holds, err);
    }
    if (s == status_ok && running.len > 0 && newest_holds) {
        s = pr_holds(l, repo, running, want, &running_holds, err);
        if (s == status_ok && !running_holds) {
            buf_format(wait, "%.*s runs %.*s:%.*s, built before the change", (int)a->name.len, a->name.ptr,
                       (int)base.len, base.ptr, (int)tag.len, tag.ptr);
        }
    }
    buf_drop(&prefix);
    forgejo_list_drop(&forgejo_tag_decl, &tags);
    return s;
}

// What the app's images say it still waits for, appended to wait.
STATUS static enum status pr_app_images(const struct pr_look *l, const struct sproto_target *t,
                                        const struct cluster_app *a, str want, const struct pr_image images[2],
                                        struct buf *wait, struct pr_error *err) {
    for (size_t i = 0; a->images.some && i < a->images.value.len && wait->len == 0; i++) {
        if (pr_component(l, t, a, buf_str(&a->images.value.items[i]), want, wait, err) != status_ok) {
            return status_failed;
        }
    }
    for (size_t i = 0; i < 2 && wait->len == 0; i++) {
        str name = buf_str(&images[i].name);
        str release = buf_str(&images[i].release);
        str tag = cluster_app_tag(a, name);
        str base = pr_path_base(name);
        if (tag.len == 0) {
            continue;
        }
        if (pr_is_version_tag(tag) && release.len > 0 && !pr_at_least(tag, release)) {
            buf_format(wait, "%.*s runs %.*s:%.*s, not %.*s yet", (int)a->name.len, a->name.ptr, (int)base.len,
                       base.ptr, (int)tag.len, tag.ptr, (int)release.len, release.ptr);
        } else if (pr_is_commit_tag(tag)) {
            bool holds = false;
            if (pr_holds(l, buf_str(&t->repo), tag, want, &holds, err) != status_ok) {
                return status_failed;
            }
            if (!holds) {
                buf_format(wait, "%.*s runs %.*s:%.*s, built before the change", (int)a->name.len, a->name.ptr,
                           (int)base.len, base.ptr, (int)tag.len, tag.ptr);
            }
        }
    }
    return status_ok;
}

// The most commits a look reads for main's newest pin.
#define PR_PIN_LOOKS ((size_t)50)

// The release a pin commit names: the last word of "Pin <image> <tag>", the PR's " (#n)" after it
// dropped; "" for any other commit.
static str pr_pin_of(str first_line) {
    str line = pr_trim(first_line);
    if (!str_starts_with(line, STR("Pin "))) {
        return STR("");
    }
    if (line.len > 0 && line.ptr[line.len - 1] == ')') {
        size_t open = line.len;
        while (open > 0 && line.ptr[open - 1] != '(') {
            open--;
        }
        if (open > 1 && line.ptr[open - 2] == ' ' && open < line.len && line.ptr[open] == '#') {
            line = pr_trim(str_slice(line, 0, open - 1));
        }
    }
    size_t at = line.len;
    while (at > 0 && line.ptr[at - 1] != ' ') {
        at--;
    }
    str tag = str_slice(line, at, line.len - at);
    return pr_is_version_tag(tag) ? tag : STR("");
}

// The release main's newest pin since from names, into out: what Argo CD reading main now would
// move repo's images to. Empty when main has pinned nothing since, or not within the commits read.
STATUS static enum status pr_main_pin(const struct pr_look *l, str repo, str from, struct buf *out,
                                      struct pr_error *err) {
    struct buf branch;
    buf_init(&branch, alloc_heap());
    struct forgejo_error ferr;
    struct forgejo_commit_list after = {0};
    enum status s = forgejo_default_branch(l->forge, repo, &branch, &ferr);
    if (s == status_ok) {
        s = forgejo_after(l->forge, repo, buf_str(&branch), from, &after, &ferr);
    }
    for (size_t i = 0; s == status_ok && i < after.len && i < PR_PIN_LOOKS && out->len == 0; i++) {
        struct forgejo_commit_info info = {0};
        s = forgejo_commit_of(l->forge, repo, buf_str(&after.items[i].sha), &info, &ferr);
        if (s == status_ok) {
            struct buf first;
            buf_init(&first, alloc_heap());
            pr_first_line(buf_str(&info.commit.message), &first);
            buf_put(out, pr_pin_of(buf_str(&first)));
            buf_drop(&first);
        }
        decl_drop(&forgejo_commit_info_decl, &info);
    }
    if (s != status_ok) {
        pr_fail_forgejo(err, &ferr);
    }
    forgejo_list_drop(&forgejo_commit_decl, &after);
    buf_drop(&branch);
    return s;
}

// Whether asking Argo CD to read main would move app a, at revision, only forward (kb
// argo-refresh-by-delivery-chain, "forward only"): main has to pin the change's own release or a
// newer one, and nothing older than what the app runs. A queued push that ran late can merge an
// older release's pin over a newer one (FORGEJO-86, anvil's v0.1.74 over v0.1.75), and a refresh
// then would deploy the downgrade. Not forward, it says what it waits for in wait, or, for an
// older pin on main, why in older. An app that runs none of the repo's images is always forward.
STATUS static enum status pr_refresh_forward(const struct pr_look *l, const struct sproto_target *t,
                                             const struct cluster_app *a, str revision, str want,
                                             const struct pr_image images[2], bool *forward, struct buf *wait,
                                             struct buf *older, struct pr_error *err) {
    *forward = true;
    bool runs = false;
    for (size_t i = 0; i < 2; i++) {
        runs = runs || cluster_app_tag(a, buf_str(&images[i].name)).len > 0;
    }
    if (!runs || l->forge == nullptr) {
        return status_ok;
    }
    struct buf pin;
    buf_init(&pin, alloc_heap());
    if (pr_main_pin(l, buf_str(&t->repo), revision.len > 0 ? revision : want, &pin, err) != status_ok) {
        buf_drop(&pin);
        return status_failed;
    }
    str name = buf_str(&a->name);
    for (size_t i = 0; i < 2 && *forward; i++) {
        str image = buf_str(&images[i].name);
        str running = cluster_app_tag(a, image);
        str release = buf_str(&images[i].release);
        if (running.len == 0) {
            continue;
        }
        // No pin since what Argo CD has: reading main moves no image, so main pins what runs.
        str pinned = pin.len > 0 ? buf_str(&pin) : running;
        str base = pr_path_base(image);
        if (pr_is_version_tag(release) && pr_is_version_tag(pinned) && !pr_at_least(pinned, release)) {
            *forward = false;
            if (pin.len == 0) {
                buf_format(wait, "main doesn't pin %.*s:%.*s yet, so %.*s isn't refreshed", (int)base.len, base.ptr,
                           (int)release.len, release.ptr, (int)name.len, name.ptr);
            } else {
                buf_format(older, "main pins %.*s:%.*s, older than the change's %.*s", (int)base.len, base.ptr,
                           (int)pinned.len, pinned.ptr, (int)release.len, release.ptr);
            }
        } else if (pin.len > 0 && pr_is_version_tag(running) && !pr_at_least(pinned, running)) {
            *forward = false;
            buf_format(older, "main pins %.*s:%.*s, older than the %.*s it runs", (int)base.len, base.ptr,
                       (int)pinned.len, pinned.ptr, (int)running.len, running.ptr);
        }
    }
    buf_drop(&pin);
    return status_ok;
}

// The refresh t asked of Argo CD for the app named app, nullptr for none.
static struct sproto_refresh *pr_refresh_of(struct sproto_target *t, str app) {
    for (size_t i = 0; i < t->refreshes.len; i++) {
        if (str_eq(buf_str(&t->refreshes.items[i].app), app)) {
            return &t->refreshes.items[i];
        }
    }
    return nullptr;
}

// What app a, at revision before the change, waits for (wait), or what went wrong (problem). Argo
// CD on the home cluster reads Git only on Forgejo's push webhook, so a lost webhook leaves the
// change undeployed until someone asks it to refresh (ORD-1091). The first look to find the app
// before the change asks, once. While the refresh is asked (the annotation is on the app) or Argo
// CD hasn't compared the app since, it waits. A refresh that came and went with the app still
// before the change, or that couldn't be asked, is a problem, told with Argo CD's events then and
// never asked again; the record keeps the events, so what the session hears stays the same. A
// refresh that would move the app back is never asked (pr_refresh_forward): an older pin on main
// is told instead, for the session and hub, on every look until main pins forward again.
STATUS static enum status pr_refresh_app(const struct pr_look *l, const struct sproto_note *n,
                                         struct sproto_target *t, const struct cluster_app *a, str revision,
                                         str want, const struct pr_image images[2], struct buf *wait,
                                         struct buf *problem, struct pr_error *err) {
    str name = buf_str(&a->name);
    str rev = pr_short(revision);
    struct sproto_refresh *r = pr_refresh_of(t, name);
    if (r == nullptr && l->refresh != nullptr) {
        bool forward = true;
        struct buf older;
        buf_init(&older, alloc_heap());
        if (pr_refresh_forward(l, t, a, revision, want, images, &forward, wait, &older, err) != status_ok) {
            buf_drop(&older);
            return status_failed;
        }
        if (older.len > 0) {
            struct sproto_notice x;
            sproto_notice_new(&x, alloc_heap(), STR("Main pins an older release: Argo CD not refreshed"),
                              buf_str(&n->title), buf_str(&n->url));
            sproto_notice_text(&x, STR("app"), name);
            sproto_notice_text(&x, STR("commit"), rev);
            sproto_notice_row(&x, STR("main"), buf_str(&older));
            sproto_notice_row(&x, STR("waiting for"), STR("main pinning the change's release or a newer one"));
            sproto_notice_claude(&x, STR("not refreshed"),
                                 STR("a refresh would deploy the older release; tell hub (kb "
                                     "argo-refresh-by-delivery-chain, forward only)"));
            sproto_notice_write(&x, problem);
            sproto_notice_drop(&x);
        }
        buf_drop(&older);
        if (!forward) {
            return status_ok;
        }
    }
    if (r == nullptr && l->refresh != nullptr) {
        bool asked = false;
        struct buf before;
        buf_init(&before, alloc_heap());
        struct pr_error why;
        if (l->refresh(l->context, name, &asked, &before, &why) != status_ok) {
            r = DECL_PUSH(t->refreshes, alloc_heap());
            pr_record_copy(&sproto_refresh_decl, &(struct sproto_refresh){0}, r);
            pr_buf_set(&r->app, name);
            r->failed = true;
            pr_buf_set(&r->events, STR("strip-owner couldn't ask: "));
            buf_put(&r->events, pr_error_text(&why));
        } else if (asked) {
            r = DECL_PUSH(t->refreshes, alloc_heap());
            pr_record_copy(&sproto_refresh_decl, &(struct sproto_refresh){0}, r);
            pr_buf_set(&r->app, name);
            pr_buf_set(&r->before, buf_str(&before));
            buf_format(wait, "asked Argo CD to refresh %.*s, at %.*s before the change", (int)name.len, name.ptr,
                       (int)rev.len, rev.ptr);
            buf_drop(&before);
            return status_ok;
        }
        buf_drop(&before);
    }
    if (r == nullptr) {
        buf_format(wait, "Argo CD has %.*s at %.*s, before the change", (int)name.len, name.ptr, (int)rev.len,
                   rev.ptr);
        return status_ok;
    }
    if (!r->failed && (a->refresh.len > 0 || str_eq(buf_str(&a->reconciled), buf_str(&r->before)))) {
        buf_format(wait, "Argo CD is refreshing %.*s, at %.*s before the change", (int)name.len, name.ptr,
                   (int)rev.len, rev.ptr);
        return status_ok;
    }
    if (!r->failed) {
        r->failed = true;
        struct pr_error why;
        pr_buf_set(&r->events, STR("")); // a record read back or made empty has no allocator yet
        if (l->events != nullptr && l->events(l->context, name, &r->events, &why) != status_ok) {
            buf_clear(&r->events);
            pr_buf_set(&r->events, STR("strip-owner couldn't read them: "));
            buf_put(&r->events, pr_error_text(&why));
        }
    }
    struct sproto_notice x;
    sproto_notice_new(&x, alloc_heap(), STR("Argo CD refresh didn't reach main"), buf_str(&n->title),
                      buf_str(&n->url));
    sproto_notice_text(&x, STR("app"), name);
    sproto_notice_text(&x, STR("commit"), rev);
    sproto_notice_row(&x, STR("waiting for"), STR("Argo CD having a commit holding the change"));
    sproto_notice_said(&x, STR("Argo CD's events"), buf_str(&r->events));
    sproto_notice_claude(&x, STR("not retried"), STR("strip-owner asks Argo CD to refresh an app once"));
    sproto_notice_write(&x, problem);
    sproto_notice_drop(&x);
    return status_ok;
}

// What app a still waits for before it runs the change (wait), or what went wrong (problem).
STATUS static enum status pr_app_runs(const struct pr_look *l, const struct sproto_note *n, struct sproto_target *t,
                                      const struct cluster_app *a, str want, const struct pr_image images[2],
                                      struct buf *wait, struct buf *problem, struct pr_error *err) {
    str repo = buf_str(&t->repo);
    str operation = buf_str(&a->operation);
    if (str_eq(operation, STR("Failed")) || str_eq(operation, STR("Error"))) {
        bool held = false;
        enum status s = pr_holds(l, repo, buf_str(&a->operation_revision), want, &held, err);
        if (s != status_ok || held) {
            struct buf head;
            buf_init(&head, alloc_heap());
            buf_put(&head, STR("Cluster sync "));
            for (size_t i = 0; i < operation.len; i++) {
                char c = operation.ptr[i];
                buf_put_byte(&head, c >= 'A' && c <= 'Z' ? (char)(c - 'A' + 'a') : c);
            }
            if (s == status_ok) {
                pr_app_notice(n, a, buf_str(&head), buf_str(&a->operation_revision), STR(""),
                              buf_str(&a->operation_message), STR("the cluster running a fix, from a new PR"),
                              problem);
            }
            buf_drop(&head);
            return s;
        }
    }
    str revision = cluster_app_revision(a, repo);
    bool held = false;
    if (pr_holds(l, repo, revision, want, &held, err) != status_ok) {
        return status_failed;
    }
    str name = buf_str(&a->name);
    str health = buf_str(&a->health);
    if (!held) {
        return pr_refresh_app(l, n, t, a, revision, want, images, wait, problem, err);
    }
    if (a->errors.len > 0) {
        pr_app_notice(n, a, STR("Cluster can't apply"), revision, STR(""), buf_str(&a->errors.items[0]),
                      STR("the cluster running a fix, from a new PR"), problem);
    } else if (!str_eq(buf_str(&a->sync), STR("Synced"))) {
        buf_format(wait, "%.*s is %.*s", (int)name.len, name.ptr, (int)a->sync.len, a->sync.ptr);
    } else if (str_eq(health, STR("Degraded")) || str_eq(health, STR("Missing"))) {
        pr_app_notice(n, a, STR("Cluster unhealthy"), revision, health, buf_str(&a->health_message),
                      STR("the app Healthy"), problem);
    } else if (!str_eq(health, STR("Healthy"))) {
        buf_format(wait, "%.*s is %.*s", (int)name.len, name.ptr, (int)health.len, health.ptr);
    } else {
        return pr_app_images(l, t, a, want, images, wait, err);
    }
    return status_ok;
}

// Every app built from t's repo: its name in t's apps, what the waiting ones wait for in t's
// cluster, and the problems, each a post of its own, in problem.
STATUS static enum status pr_apps_of(const struct pr_look *l, const struct sproto_note *n, struct sproto_target *t,
                                     const struct cluster_apps *apps, str want, const struct pr_image images[2],
                                     bool *waiting, struct buf *problem, struct pr_error *err) {
    struct forgejo_strings names = {0};
    struct buf waits;
    buf_init(&waits, alloc_heap());
    struct buf wait;
    buf_init(&wait, alloc_heap());
    struct buf one;
    buf_init(&one, alloc_heap());
    enum status s = status_ok;
    *waiting = false;
    for (size_t i = 0; i < apps->len && s == status_ok; i++) {
        const struct cluster_app *a = &apps->items[i];
        if (!cluster_app_from(a, buf_str(&t->repo))) {
            continue;
        }
        *DECL_PUSH(names, alloc_heap()) = pr_buf_of(buf_str(&a->name));
        buf_clear(&wait);
        buf_clear(&one);
        s = pr_app_runs(l, n, t, a, want, images, &wait, &one, err);
        if (s == status_ok && one.len > 0) {
            if (problem->len > 0) {
                buf_put(problem, STR("\n\n"));
            }
            buf_put(problem, buf_str(&one));
        } else if (s == status_ok && wait.len > 0) {
            if (*waiting) {
                buf_put(&waits, STR("; "));
            }
            buf_put(&waits, buf_str(&wait));
            *waiting = true;
        }
    }
    if (s == status_ok) {
        forgejo_list_drop(&decl_string, &t->apps);
        for (size_t i = 0; i < names.len; i++) {
            *DECL_PUSH(t->apps, alloc_heap()) = names.items[i];
            names.items[i] = (struct buf){0};
        }
        pr_buf_set(&t->cluster, buf_str(&waits));
    }
    buf_drop(&one);
    buf_drop(&wait);
    buf_drop(&waits);
    forgejo_list_drop(&decl_string, &names);
    return s;
}

enum status pr_deployed(const struct pr_look *l, const struct sproto_note *n, struct sproto_target *t,
                        struct buf *problem, struct pr_error *err) {
    if (l->cluster == nullptr) {
        t->deployed = true;
        return status_ok;
    }
    struct cluster_apps apps = {0};
    struct pr_error why;
    if (l->cluster(l->context, &apps, &why) != status_ok) {
        pr_buf_set(&t->cluster, pr_error_text(&why));
        cluster_apps_drop(&apps);
        return status_ok;
    }
    struct buf want;
    buf_init(&want, alloc_heap());
    struct pr_image images[2] = {0};
    bool waiting = false;
    size_t before = problem->len;
    enum status s = pr_change(l, n, t, &want, err);
    if (s == status_ok) {
        s = pr_images(l, t, images, err);
    }
    if (s == status_ok) {
        s = pr_apps_of(l, n, t, &apps, buf_str(&want), images, &waiting, problem, err);
    }
    if (s == status_ok && problem->len == before) {
        t->deployed = !waiting;
    }
    pr_images_drop(images);
    buf_drop(&want);
    cluster_apps_drop(&apps);
    return s;
}

// --- The applier ---------------------------------------------------------------------------------

// What applies repo where it runs, "" for nothing (appended to source), and whether it applies the
// repo's releases rather than each push. A failure reading the topics comes with what was read.
STATUS static enum status pr_applier_of(const struct pr_look *l, str repo, struct buf *source, bool *on_release,
                                        struct pr_error *err) {
    *on_release = false;
    if (str_eq(repo, STR(PR_HOMESVC_REPO))) {
        buf_put(source, STR(PR_NAS_APPLIER));
        *on_release = true;
        return status_ok;
    }
    struct pr_repo_topics e = {0};
    bool listed = false;
    enum status s = pr_look_suites(l, repo, &e, &listed, err);
    if (s == status_ok) {
        buf_put(source, e.nas ? STR(PR_NAS_APPLIER) : buf_str(&e.applier));
        *on_release = source->len > 0 && pr_has_suite(&e, STR("release"));
    }
    pr_repo_topics_drop(&e);
    return s;
}

// What r, the applier's latest report, says of t (want: the change's commit; held: r's commit holds
// it).
static void pr_applier_said(const struct sproto_note *n, struct sproto_target *t, str source,
                            const struct pr_apply_report *r, bool held, struct buf *problem) {
    str name = pr_path_base(buf_str(&t->repo));
    str to = pr_short(buf_str(&r->to));
    str action = buf_str(&r->action);
    bool failed = str_eq(action, STR(PR_REPORT_FAILED));
    struct buf v;
    buf_init(&v, alloc_heap());
    if (!held && failed) {
        buf_format(&v, "%.*s failed to apply %.*s at %.*s, before the change", (int)source.len, source.ptr,
                   (int)name.len, name.ptr, (int)to.len, to.ptr);
    } else if (!held) {
        buf_format(&v, "%.*s has %.*s at %.*s, before the change", (int)source.len, source.ptr, (int)name.len,
                   name.ptr, (int)to.len, to.ptr);
    } else if (str_eq(action, STR(PR_REPORT_APPLIED))) {
        t->applied = true;
        pr_buf_set(&t->applied_commit, buf_str(&r->to));
    } else if (failed) {
        struct sproto_notice x;
        sproto_notice_new(&x, alloc_heap(), STR("Apply failed"), buf_str(&n->title), buf_str(&n->url));
        sproto_notice_text(&x, STR("repo"), name);
        sproto_notice_text(&x, STR("commit"), to);
        pr_first_line(buf_str(&r->reason), &v);
        sproto_notice_text(&x, source, buf_str(&v));
        buf_clear(&v);
        buf_format(&v, "%.*s applying a commit holding the change", (int)source.len, source.ptr);
        sproto_notice_row(&x, STR("waiting for"), buf_str(&v));
        sproto_notice_claude(&x, STR("fix"), STR("a new PR, for a fault in the change"));
        sproto_notice_write(&x, problem);
        sproto_notice_drop(&x);
        buf_drop(&v);
        return;
    } else {
        struct buf quoted;
        buf_init(&quoted, alloc_heap());
        pr_quote(action, &quoted);
        buf_format(&v, "%.*s said %.*s of %.*s at %.*s", (int)source.len, source.ptr, (int)quoted.len, quoted.ptr,
                   (int)name.len, name.ptr, (int)to.len, to.ptr);
        buf_drop(&quoted);
    }
    pr_buf_set(&t->applying, buf_str(&v));
    buf_drop(&v);
}

enum status pr_on_applier(const struct pr_look *l, const struct sproto_note *n, struct sproto_target *t,
                          struct buf *problem, struct pr_error *err) {
    if (l->reports == nullptr) {
        t->applied = true;
        return status_ok;
    }
    struct buf source;
    buf_init(&source, alloc_heap());
    bool on_release = false;
    if (pr_applier_of(l, buf_str(&t->repo), &source, &on_release, err) != status_ok) {
        buf_drop(&source);
        return status_failed;
    }
    if (source.len == 0 || (on_release && t->tag.len == 0)) {
        t->applied = true;
        buf_drop(&source);
        return status_ok;
    }
    pr_buf_set(&t->applier, buf_str(&source));
    struct pr_apply_reports reports = {0};
    struct pr_error why;
    enum status s = status_ok;
    if (l->reports(l->context, buf_str(&source), buf_str(&t->repo), n->merged, &reports, &why) != status_ok) {
        pr_buf_set(&t->applying, pr_error_text(&why));
    } else if (reports.len == 0) {
        pr_buf_set(&t->applying, STR(""));
        buf_format(&t->applying, "no word from %.*s since the merge", (int)source.len, source.ptr);
    } else {
        const struct pr_apply_report *r = &reports.items[reports.len - 1];
        struct buf want;
        buf_init(&want, alloc_heap());
        bool held = false;
        s = pr_change(l, n, t, &want, err);
        if (s == status_ok) {
            s = pr_holds(l, buf_str(&t->repo), buf_str(&r->to), buf_str(&want), &held, err);
        }
        if (s == status_ok) {
            pr_applier_said(n, t, buf_str(&source), r, held, problem);
        }
        buf_drop(&want);
    }
    pr_apply_reports_drop(&reports);
    buf_drop(&source);
    return s;
}
