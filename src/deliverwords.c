// What following a delivery reads without asking Forgejo (deliver.go, workflows.go, pcwords.go and
// pcs.go's plain parts): a workflow's triggers, GitHub's branch globs, release and module versions,
// a repo's topics, the failed runs a commit's statuses name, at-update's list and what a delivery
// job's log says of each PC.
#include "internal.h"

#include "base/dates.h"

#include <tomlc17.h>

// --- Go's path (slash-separated) -----------------------------------------------------------------

// Go's path.Clean, appended.
static void pr_path_clean(str p, struct buf *out) {
    if (p.len == 0) {
        buf_put(out, STR("."));
        return;
    }
    size_t base = out->len;
    bool rooted = p.ptr[0] == '/';
    size_t r = 0;
    size_t dotdot = 0;
    if (rooted) {
        buf_put_byte(out, '/');
        r = 1;
        dotdot = 1;
    }
    while (r < p.len) {
        size_t w = out->len - base;
        if (p.ptr[r] == '/' || (p.ptr[r] == '.' && (r + 1 == p.len || p.ptr[r + 1] == '/'))) {
            r++;
        } else if (p.ptr[r] == '.' && p.ptr[r + 1] == '.' && (r + 2 == p.len || p.ptr[r + 2] == '/')) {
            r += 2;
            if (w > dotdot) {
                w--;
                while (w > dotdot && out->ptr[base + w] != '/') {
                    w--;
                }
                out->len = base + w;
            } else if (!rooted) {
                if (w > 0) {
                    buf_put_byte(out, '/');
                }
                buf_put(out, STR(".."));
                dotdot = out->len - base;
            }
        } else {
            if ((rooted && w != 1) || (!rooted && w != 0)) {
                buf_put_byte(out, '/');
            }
            for (; r < p.len && p.ptr[r] != '/'; r++) {
                buf_put_byte(out, p.ptr[r]);
            }
        }
    }
    if (out->len == base) {
        buf_put(out, STR("."));
    }
}

void pr_path_dir(str p, struct buf *out) {
    size_t i = p.len;
    while (i > 0 && p.ptr[i - 1] != '/') {
        i--;
    }
    pr_path_clean(str_slice(p, 0, i), out);
}

void pr_path_join(str a, str b, struct buf *out) {
    if (a.len == 0 && b.len == 0) {
        return;
    }
    struct buf joined = pr_buf_of(a);
    if (a.len > 0 && b.len > 0) {
        buf_put_byte(&joined, '/');
    }
    buf_put(&joined, b);
    pr_path_clean(buf_str(&joined), out);
    buf_drop(&joined);
}

bool pr_equal_fold(str a, str b) {
    if (a.len != b.len) {
        return false;
    }
    for (size_t i = 0; i < a.len; i++) {
        char x = a.ptr[i];
        char y = b.ptr[i];
        x = (char)(x >= 'A' && x <= 'Z' ? x + 32 : x);
        y = (char)(y >= 'A' && y <= 'Z' ? y + 32 : y);
        if (x != y) {
            return false;
        }
    }
    return true;
}

// --- A workflow's triggers (workflows.go) ---------------------------------------------------------

str pr_unquote(str s) {
    s = pr_trim(s);
    while (s.len > 0 && (s.ptr[0] == '"' || s.ptr[0] == '\'')) {
        s = str_slice(s, 1, s.len - 1);
    }
    while (s.len > 0 && (s.ptr[s.len - 1] == '"' || s.ptr[s.len - 1] == '\'')) {
        s.len--;
    }
    return s;
}

size_t pr_indent(str l) {
    size_t n = 0;
    while (n < l.len && l.ptr[n] == ' ') {
        n++;
    }
    return n;
}

bool pr_flow_list(str s, struct forgejo_strings *out) {
    if (str_starts_with(s, STR("{"))) {
        return false;
    }
    str inner = s;
    str rest;
    if (pr_strip_prefix(s, STR("["), &rest)) {
        if (!pr_strip_suffix(rest, STR("]"), &inner)) {
            return false;
        }
    }
    for (;;) {
        str v = inner;
        str after = STR("");
        bool more = pr_cut(inner, STR(","), &v, &after);
        v = pr_unquote(v);
        if (v.len > 0) {
            *DECL_PUSH(*out, alloc_heap()) = pr_buf_of(v);
        }
        if (!more) {
            return true;
        }
        inner = after;
    }
}

// Whether s matches glob from its start to its end: ** any text, * any text but a slash.
static bool pr_glob(str g, str s) {
    if (g.len == 0) {
        return s.len == 0;
    }
    if (g.ptr[0] == '*') {
        bool any = g.len > 1 && g.ptr[1] == '*';
        str rest = str_slice(g, any ? 2 : 1, g.len);
        for (size_t i = 0; i <= s.len; i++) {
            if (pr_glob(rest, str_slice(s, i, s.len))) {
                return true;
            }
            if (i < s.len && !any && s.ptr[i] == '/') {
                return false;
            }
        }
        return false;
    }
    return s.len > 0 && s.ptr[0] == g.ptr[0] && pr_glob(str_slice(g, 1, g.len), str_slice(s, 1, s.len));
}

bool pr_matches_any(const struct buf *globs, size_t count, str branch, bool *known) {
    bool hit = false;
    for (size_t i = 0; i < count; i++) {
        str g = buf_str(&globs[i]);
        for (size_t k = 0; k < g.len; k++) {
            char c = g.ptr[k];
            if (c == '?' || c == '+' || c == '[' || c == ']' || c == '!') {
                *known = false;
                return false;
            }
        }
        if (pr_glob(g, branch)) {
            hit = true;
        }
    }
    *known = true;
    return hit;
}

static struct pr_event *pr_event_find(struct pr_events *e, str name) {
    for (size_t i = 0; i < e->len; i++) {
        if (str_eq(buf_str(&e->items[i].name), name)) {
            return &e->items[i];
        }
    }
    return nullptr;
}

static void pr_filters_clear(struct pr_event *ev) {
    for (size_t i = 0; i < ev->len; i++) {
        buf_drop(&ev->filters[i].key);
        forgejo_list_drop(&decl_string, &ev->filters[i].values);
    }
    ev->len = 0;
}

// Go's events[name] = Filters{}: a new event, or one emptied.
static void pr_event_set(struct pr_events *e, str name) {
    struct pr_event *ev = pr_event_find(e, name);
    if (ev != nullptr) {
        pr_filters_clear(ev);
        return;
    }
    if (e->len == e->cap) {
        size_t cap = e->cap == 0 ? 4 : e->cap * 2;
        e->items = e->items == nullptr ? ALLOC(alloc_heap(), typeof(*e->items), cap)
                   : ALLOC_RESIZE(alloc_heap(), e->items, e->cap, cap);
        e->cap = cap;
    }
    e->items[e->len] = (struct pr_event){.name = pr_buf_of(name)};
    e->len++;
}

static struct pr_filter *pr_filter_find(struct pr_event *ev, str key) {
    for (size_t i = 0; i < ev->len; i++) {
        if (str_eq(buf_str(&ev->filters[i].key), key)) {
            return &ev->filters[i];
        }
    }
    return nullptr;
}

// The event's filter key, emptied when empty says (Go's filters[key] = values), else as it is.
static struct pr_filter *pr_filter_at(struct pr_event *ev, str key, bool empty) {
    struct pr_filter *f = pr_filter_find(ev, key);
    if (f != nullptr) {
        if (empty) {
            forgejo_list_drop(&decl_string, &f->values);
        }
        return f;
    }
    if (ev->len == ev->cap) {
        size_t cap = ev->cap == 0 ? 4 : ev->cap * 2;
        ev->filters = ev->filters == nullptr ? ALLOC(alloc_heap(), typeof(*ev->filters), cap)
                      : ALLOC_RESIZE(alloc_heap(), ev->filters, ev->cap, cap);
        ev->cap = cap;
    }
    ev->filters[ev->len] = (struct pr_filter){.key = pr_buf_of(key)};
    return &ev->filters[ev->len++];
}

void pr_events_drop(struct pr_events *e) {
    for (size_t i = 0; i < e->len; i++) {
        pr_filters_clear(&e->items[i]);
        ALLOC_DROP(alloc_heap(), e->items[i].filters, e->items[i].cap);
        buf_drop(&e->items[i].name);
    }
    ALLOC_DROP(alloc_heap(), e->items, e->cap);
    *e = (struct pr_events){0};
}

const struct pr_event *pr_event_get(const struct pr_events *e, str name) {
    return pr_event_find((struct pr_events *)e, name);
}

const struct pr_filter *pr_filter_get(const struct pr_event *ev, str key) {
    return ev == nullptr ? nullptr : pr_filter_find((struct pr_event *)ev, key);
}

// The workflow's lines as on_events reads them: a comment cut off, trailing blanks trimmed.
static void pr_event_lines(str text, str **lines, size_t *count, size_t *cap) {
    for (;;) {
        str l = text;
        str after = STR("");
        bool more = pr_cut(text, STR("\n"), &l, &after);
        size_t hash = str_find(l, STR(" #"));
        l = str_slice(l, 0, hash);
        if (str_starts_with(pr_trim(l), STR("#"))) {
            l = STR("");
        }
        while (l.len > 0 && (l.ptr[l.len - 1] == ' ' || l.ptr[l.len - 1] == '\t' || l.ptr[l.len - 1] == '\r')) {
            l.len--;
        }
        if (*count == *cap) {
            size_t grown = *cap == 0 ? 32 : *cap * 2;
            *lines = *lines == nullptr ? ALLOC(alloc_heap(), typeof(**lines), grown)
                     : ALLOC_RESIZE(alloc_heap(), *lines, *cap, grown);
            *cap = grown;
        }
        (*lines)[(*count)++] = l;
        if (!more) {
            return;
        }
        text = after;
    }
}

// Reads the block under on: from lines[from], into e; false for a shape it doesn't read.
static bool pr_event_block(const str *lines, size_t count, size_t from, struct pr_events *e) {
    str event = STR("");
    str filter = STR("");
    int64_t ev_indent = -1;
    for (size_t i = from; i < count; i++) {
        str l = lines[i];
        if (l.len == 0) {
            continue;
        }
        int64_t in = (int64_t)pr_indent(l);
        str t = pr_trim(l);
        if (in == 0) {
            break;
        }
        if (ev_indent < 0) {
            ev_indent = in;
        }
        str item;
        if (in < ev_indent) {
            return false;
        }
        if (in == ev_indent) {
            filter = STR("");
            if (pr_strip_prefix(t, STR("- "), &item)) {
                event = pr_unquote(item);
                pr_event_set(e, event);
                continue;
            }
            str k = t;
            str v = STR("");
            pr_cut(t, STR(":"), &k, &v);
            event = pr_unquote(k);
            pr_event_set(e, event);
            v = pr_trim(v);
            if (v.len > 0 && !str_eq(v, STR("{}")) && !str_eq(v, STR("null"))) {
                pr_filter_at(pr_event_find(e, event), STR("?"), true);
            }
        } else if (event.len == 0) {
            return false;
        } else if (!str_starts_with(event, STR("pull_request")) && !str_eq(event, STR("push"))) {
            // Only a PR or push event's filters are read; another's can be any YAML.
        } else {
            struct pr_event *ev = pr_event_find(e, event);
            if (pr_strip_prefix(t, STR("- "), &item) && filter.len > 0) {
                struct pr_filter *f = pr_filter_at(ev, filter, false);
                *DECL_PUSH(f->values, alloc_heap()) = pr_buf_of(pr_unquote(item));
                continue;
            }
            str k = t;
            str v = STR("");
            if (!pr_cut(t, STR(":"), &k, &v)) {
                pr_filter_at(ev, STR("?"), true);
                continue;
            }
            filter = pr_unquote(k);
            pr_filter_at(ev, filter, true);
            v = pr_trim(v);
            if (v.len > 0) {
                struct forgejo_strings values = {0};
                if (!pr_flow_list(v, &values)) {
                    pr_filter_at(ev, STR("?"), true);
                }
                struct pr_filter *f = pr_filter_at(ev, filter, true);
                f->values = values;
            }
        }
    }
    return true;
}

bool pr_on_events(str text, struct pr_events *out) {
    str *lines = nullptr;
    size_t count = 0;
    size_t cap = 0;
    pr_event_lines(text, &lines, &count, &cap);
    bool read = false;
    for (size_t i = 0; i < count; i++) {
        str l = lines[i];
        str key = l;
        str rest = STR("");
        if (!pr_cut(l, STR(":"), &key, &rest) || pr_indent(l) != 0 || !str_eq(pr_unquote(key), STR("on"))) {
            continue;
        }
        rest = pr_trim(rest);
        if (rest.len > 0) {
            struct forgejo_strings names = {0};
            read = pr_flow_list(rest, &names);
            for (size_t n = 0; n < names.len; n++) {
                pr_event_set(out, buf_str(&names.items[n]));
            }
            forgejo_list_drop(&decl_string, &names);
        } else {
            read = pr_event_block(lines, count, i + 1, out);
        }
        break;
    }
    ALLOC_DROP(alloc_heap(), lines, cap);
    return read;
}

bool pr_push_path_filtered(str workflow) {
    struct pr_events events = {0};
    bool filtered = false;
    if (pr_on_events(workflow, &events)) {
        const struct pr_event *push = pr_event_get(&events, STR("push"));
        filtered = pr_filter_get(push, STR("paths")) != nullptr || pr_filter_get(push, STR("paths-ignore")) != nullptr;
    }
    pr_events_drop(&events);
    return filtered;
}

str pr_workflow_title(str workflow, str file) {
    for (;;) {
        str line = workflow;
        str after = STR("");
        bool more = pr_cut(workflow, STR("\n"), &line, &after);
        str key = line;
        str rest = STR("");
        if (pr_cut(line, STR(":"), &key, &rest) && pr_indent(line) == 0 && str_eq(pr_unquote(key), STR("name"))) {
            str title = pr_unquote(str_slice(rest, 0, str_find(rest, STR(" #"))));
            if (title.len > 0) {
                return title;
            }
        }
        if (!more) {
            return file;
        }
        workflow = after;
    }
}

void pr_triggers(str workflow, struct buf *out) {
    struct buf text;
    buf_init(&text, alloc_heap());
    pr_no_cr(workflow, &text);
    str rest = buf_str(&text);
    bool inside = false;
    bool first = true;
    for (;;) {
        str line = rest;
        str after = STR("");
        bool more = pr_cut(rest, STR("\n"), &line, &after);
        bool take = false;
        if (str_starts_with(line, STR("on:"))) {
            inside = true;
            take = true;
        } else if (inside && line.len > 0 && line.ptr[0] != ' ' && line.ptr[0] != '#') {
            break;
        } else if (inside) {
            take = true;
        }
        if (take) {
            if (!first) {
                buf_put_byte(out, '\n');
            }
            buf_put(out, line);
            first = false;
        }
        if (!more) {
            break;
        }
        rest = after;
    }
    buf_drop(&text);
}

bool pr_push_runs_on(str workflow, str branch) {
    struct buf text;
    buf_init(&text, alloc_heap());
    pr_no_cr(workflow, &text);
    struct pr_events events = {0};
    bool runs = false;
    if (!pr_on_events(buf_str(&text), &events)) {
        struct buf on;
        buf_init(&on, alloc_heap());
        pr_triggers(workflow, &on);
        runs = pr_contains(buf_str(&on), STR("push"));
        buf_drop(&on);
    } else {
        const struct pr_event *push = pr_event_get(&events, STR("push"));
        const struct pr_filter *branches = pr_filter_get(push, STR("branches"));
        const struct pr_filter *ignored = pr_filter_get(push, STR("branches-ignore"));
        bool known = false;
        if (push == nullptr) {
            runs = false;
        } else if (pr_filter_get(push, STR("?")) != nullptr) {
            runs = true;
        } else if (branches != nullptr) {
            bool hit = pr_matches_any(branches->values.items, branches->values.len, branch, &known);
            runs = !known || hit;
        } else if (ignored != nullptr) {
            bool hit = pr_matches_any(ignored->values.items, ignored->values.len, branch, &known);
            runs = !known || !hit;
        } else {
            runs = pr_filter_get(push, STR("tags")) == nullptr && pr_filter_get(push, STR("tags-ignore")) == nullptr;
        }
    }
    pr_events_drop(&events);
    buf_drop(&text);
    return runs;
}

// --- Modules and versions -------------------------------------------------------------------------

bool pr_names(str workflow, str module) {
    struct buf pattern;
    buf_init(&pattern, alloc_heap());
    buf_put(&pattern, STR("(^|[\\t\\n\\f\\r '\"])"));
    pr_pattern_quote(module, &pattern);
    buf_put(&pattern, STR("(\\z|[\\t\\n\\f\\r '\",@])"));
    bool found = pr_match_text(buf_str(&pattern), workflow, nullptr, 0);
    buf_drop(&pattern);
    return found;
}

str pr_required(str gomod, str module) {
    struct buf pattern;
    buf_init(&pattern, alloc_heap());
    buf_put(&pattern, STR("(?m)^[\\t\\n\\f\\r ]*(?:require[\\t\\n\\f\\r ]+)?"));
    pr_pattern_quote(module, &pattern);
    buf_put(&pattern, STR("[\\t\\n\\f\\r ]+(v[^\\t\\n\\f\\r ]+)"));
    str groups[2] = {0};
    if (!pr_match_text(buf_str(&pattern), gomod, groups, 2)) {
        groups[1] = STR("");
    }
    buf_drop(&pattern);
    return groups[1];
}

// The i'th number of a version tag, 0 past its end: v1.2 is v1.2.0 (AGT-29).
static int64_t pr_version_part(str tag, size_t i) {
    str rest;
    if (pr_strip_prefix(tag, STR("v"), &rest)) {
        tag = rest;
    }
    str before = tag;
    pr_cut(tag, STR("-"), &before, &rest);
    tag = before;
    for (size_t k = 0;; k++) {
        str part = tag;
        str after = STR("");
        bool more = pr_cut(tag, STR("."), &part, &after);
        if (k == i) {
            return pr_atoi(part);
        }
        if (!more) {
            return 0;
        }
        tag = after;
    }
}

// How many numbers a version tag has.
static size_t pr_version_parts(str tag) {
    str rest;
    if (pr_strip_prefix(tag, STR("v"), &rest)) {
        tag = rest;
    }
    str before = tag;
    pr_cut(tag, STR("-"), &before, &rest);
    size_t n = 1;
    for (size_t i = 0; i < before.len; i++) {
        n += before.ptr[i] == '.';
    }
    return n;
}

bool pr_at_least(str have, str want) {
    size_t a = pr_version_parts(have);
    size_t b = pr_version_parts(want);
    size_t n = a > b ? a : b;
    for (size_t i = 0; i < n; i++) {
        int64_t x = i < a ? pr_version_part(have, i) : 0;
        int64_t y = i < b ? pr_version_part(want, i) : 0;
        if (x != y) {
            return x > y;
        }
    }
    return true;
}

bool pr_go_at_least(str have, str want) {
    if (pr_semver_valid(have) && pr_semver_valid(want)) {
        return pr_semver_compare(have, want) >= 0;
    }
    return pr_at_least(have, want);
}

void pr_shown_version(str version, struct buf *out) {
    buf_put(out, pr_match_groups(pr_pattern_commit_tag, version, nullptr, 0) ? pr_short(version) : version);
}

// --- A repo's topics (PIPT-78) --------------------------------------------------------------------

static const char *const pr_push_suites[] = {"release", "cluster-service", "web-app", "tofu", "docs"};

void pr_read_topics(const struct buf *topics, size_t count, struct pr_repo_topics *out) {
    for (size_t i = 0; i < count; i++) {
        str t = buf_str(&topics[i]);
        str rest;
        if (pr_strip_prefix(t, STR("ci-"), &rest)) {
            *DECL_PUSH(out->suites, alloc_heap()) = pr_buf_of(rest);
            continue;
        }
        *DECL_PUSH(out->topics, alloc_heap()) = pr_buf_of(t);
        str service;
        str place;
        if (str_eq(t, STR("nas"))) {
            out->nas = true;
        } else if (pr_strip_prefix(t, STR("applier-"), &rest) && pr_cut(rest, STR("."), &service, &place) &&
                   out->applier.len == 0) {
            pr_buf_set(&out->applier, service);
            buf_put_byte(&out->applier, '/');
            buf_put(&out->applier, place);
        }
    }
}

void pr_repo_topics_drop(struct pr_repo_topics *e) {
    forgejo_list_drop(&decl_string, &e->suites);
    forgejo_list_drop(&decl_string, &e->topics);
    buf_drop(&e->applier);
    *e = (struct pr_repo_topics){0};
}

static bool pr_listed(const struct forgejo_strings *l, str s) {
    for (size_t i = 0; i < l->len; i++) {
        if (str_eq(buf_str(&l->items[i]), s)) {
            return true;
        }
    }
    return false;
}

bool pr_has_suite(const struct pr_repo_topics *e, str s) {
    return pr_listed(&e->suites, s);
}

bool pr_has_topic(const struct pr_repo_topics *e, str s) {
    return pr_listed(&e->topics, s);
}

str pr_delivery_job(const struct pr_repo_topics *e) {
    if (!pr_has_suite(e, STR("release")) || pr_has_topic(e, STR("release-module")) || !pr_has_topic(e, STR("app"))) {
        return STR("");
    }
    return STR(SPROTO_JOB_DELIVER);
}

bool pr_pushes(const struct pr_repo_topics *e) {
    for (size_t i = 0; i < sizeof pr_push_suites / sizeof pr_push_suites[0]; i++) {
        if (pr_has_suite(e, str_from(pr_push_suites[i]))) {
            return true;
        }
    }
    return false;
}

str pr_publisher(const struct pr_repo_topics *e) {
    if (pr_has_suite(e, STR("release"))) {
        return STR("release/ci.yml");
    }
    if (pr_has_suite(e, STR("cluster-service"))) {
        return STR("cluster-service/ci.yml");
    }
    if (pr_has_suite(e, STR("web-app"))) {
        return STR("web-app/ci.yml");
    }
    return STR("");
}

bool pr_main_only(const struct sproto_check *c) {
    if (!str_eq(buf_str(&c->state), STR(SPROTO_CHECK_SKIPPED))) {
        return false;
    }
    for (size_t i = 0; i < sizeof pr_push_suites / sizeof pr_push_suites[0]; i++) {
        struct buf prefix;
        buf_init(&prefix, alloc_heap());
        buf_format(&prefix, "Suite %s / ", pr_push_suites[i]);
        bool on = str_starts_with(buf_str(&c->name), buf_str(&prefix));
        buf_drop(&prefix);
        if (on) {
            return true;
        }
    }
    return false;
}

int64_t pr_late_after(int64_t usual) {
    if (usual <= 0) {
        return (int64_t)30 * 60;
    }
    int64_t least = (int64_t)10 * 60;
    return 3 * usual > least ? 3 * usual : least;
}

// --- Runs on a commit -----------------------------------------------------------------------------

void pr_run_page(str repo, int64_t number, struct buf *out) {
    buf_format(out, "https://%s/%.*s/actions/runs/%lld", FORGEJO_HOST, (int)repo.len, repo.ptr, (long long)number);
}

str pr_workflow_of(const struct forgejo_status *s) {
    str context = buf_str(&s->context);
    str w = context;
    str rest;
    pr_cut(context, STR(" / "), &w, &rest);
    return w;
}

void pr_failed_runs_drop(struct pr_failed_runs *l) {
    for (size_t i = 0; i < l->len; i++) {
        buf_drop(&l->items[i].url);
    }
    ALLOC_DROP(alloc_heap(), l->items, l->cap);
    *l = (struct pr_failed_runs){0};
}

struct pr_failed_run *pr_failed_runs_push(struct pr_failed_runs *l, str repo, int64_t number, bool dead) {
    if (l->len == l->cap) {
        size_t cap = l->cap == 0 ? 4 : l->cap * 2;
        l->items = l->items == nullptr ? ALLOC(alloc_heap(), typeof(*l->items), cap)
                   : ALLOC_RESIZE(alloc_heap(), l->items, l->cap, cap);
        l->cap = cap;
    }
    struct pr_failed_run *r = &l->items[l->len++];
    *r = (struct pr_failed_run){.number = number, .dead = dead};
    buf_init(&r->url, alloc_heap());
    pr_run_page(repo, number, &r->url);
    return r;
}

const struct pr_failed_run *pr_failed_run_of(const struct pr_failed_runs *l, int64_t number) {
    for (size_t i = 0; i < l->len; i++) {
        if (l->items[i].number == number) {
            return &l->items[i];
        }
    }
    return nullptr;
}

void pr_failed_runs_sort(struct pr_failed_runs *l) {
    for (size_t i = 1; i < l->len; i++) {
        for (size_t k = i; k > 0 && l->items[k - 1].number > l->items[k].number; k--) {
            struct pr_failed_run t = l->items[k];
            l->items[k] = l->items[k - 1];
            l->items[k - 1] = t;
        }
    }
}

void pr_failed_runs(str repo, const struct forgejo_status_list *statuses, struct pr_failed_runs *out) {
    for (size_t i = 0; i < statuses->len; i++) {
        const struct forgejo_status *s = &statuses->items[i];
        int64_t number = pr_run_number(s);
        int64_t pending = 0;
        int64_t failing = 0;
        int64_t neutral = 0;
        pr_tally_one(s, &pending, &failing, &neutral);
        if (number == 0 || failing == 0) {
            continue;
        }
        struct pr_failed_run *r = (struct pr_failed_run *)pr_failed_run_of(out, number);
        if (r == nullptr) {
            r = pr_failed_runs_push(out, repo, number, false);
        }
        r->dead = r->dead || str_eq(buf_str(&s->status), STR(PR_ABANDONED));
    }
    pr_failed_runs_sort(out);
}

void pr_run_links(const struct pr_failed_runs *runs, struct buf *out) {
    for (size_t i = 0; i < runs->len; i++) {
        if (i > 0) {
            buf_put(out, STR(", "));
        }
        struct buf name;
        buf_init(&name, alloc_heap());
        buf_format(&name, "run %lld", (long long)runs->items[i].number);
        sproto_link(buf_str(&name), buf_str(&runs->items[i].url), out);
        buf_drop(&name);
    }
}

// Whether commit c holds the sha the memo was started on: 1 yes, 0 no, -1 not known yet.
struct pr_hold_memo {
    const struct forgejo_commit_list *commits;
    str *shas;
    int *holds;
    size_t len;
    size_t cap;
};

static int *pr_hold_entry(struct pr_hold_memo *m, str c) {
    for (size_t i = 0; i < m->len; i++) {
        if (str_eq(m->shas[i], c)) {
            return &m->holds[i];
        }
    }
    return nullptr;
}

static int *pr_hold_add(struct pr_hold_memo *m, str c, int h) {
    if (m->len == m->cap) {
        size_t cap = m->cap == 0 ? 16 : m->cap * 2;
        m->shas = m->shas == nullptr ? ALLOC(alloc_heap(), typeof(*m->shas), cap)
                  : ALLOC_RESIZE(alloc_heap(), m->shas, m->cap, cap);
        m->holds = m->holds == nullptr ? ALLOC(alloc_heap(), typeof(*m->holds), cap)
                   : ALLOC_RESIZE(alloc_heap(), m->holds, m->cap, cap);
        m->cap = cap;
    }
    m->shas[m->len] = c;
    m->holds[m->len] = h;
    return &m->holds[m->len++];
}

static bool pr_holds_sha(struct pr_hold_memo *m, str c) {
    int *known = pr_hold_entry(m, c);
    if (known != nullptr) {
        return *known == 1;
    }
    pr_hold_add(m, c, 0);
    for (size_t i = 0; i < m->commits->len; i++) {
        const struct forgejo_commit *k = &m->commits->items[i];
        if (!str_eq(buf_str(&k->sha), c)) {
            continue;
        }
        for (size_t p = 0; p < k->parents.len; p++) {
            if (pr_holds_sha(m, buf_str(&k->parents.items[p].sha))) {
                *pr_hold_entry(m, c) = 1;
                return true;
            }
        }
    }
    return *pr_hold_entry(m, c) == 1;
}

void pr_holders(const struct forgejo_commit_list *commits, str sha, struct forgejo_strings *out) {
    struct pr_hold_memo m = {.commits = commits};
    pr_hold_add(&m, sha, 1);
    for (size_t i = commits->len; i > 0; i--) {
        str c = buf_str(&commits->items[i - 1].sha);
        if (pr_holds_sha(&m, c)) {
            *DECL_PUSH(*out, alloc_heap()) = pr_buf_of(c);
        }
    }
    ALLOC_DROP(alloc_heap(), m.shas, m.cap);
    ALLOC_DROP(alloc_heap(), m.holds, m.cap);
}

int64_t pr_page_number(str page) {
    int64_t n = pr_status_run(page);
    return n < 0 ? 0 : n;
}

// --- A landing's batch (MQ-11) --------------------------------------------------------------------

const struct forgejo_status *pr_batch_status(const struct forgejo_status_list *statuses) {
    for (size_t i = 0; i < statuses->len; i++) {
        if (forgejo_is_queue_context(buf_str(&statuses->items[i].context), STR(PR_BATCH_CONTEXT))) {
            return &statuses->items[i];
        }
    }
    return nullptr;
}

int64_t pr_batch_run(const struct forgejo_status *s) {
    str groups[2] = {0};
    if (!pr_match_groups(pr_pattern_batch_run_page, buf_str(&s->target_url), groups, 2)) {
        return 0;
    }
    return pr_atoi(groups[1]);
}

str pr_landing(const struct forgejo_status *s) {
    str groups[2] = {0};
    if (!pr_match_groups(pr_pattern_batch_named, buf_str(&s->description), groups, 2)) {
        return STR("a landing");
    }
    return groups[1];
}

void pr_batch_link(const struct forgejo_status *s, struct buf *out) {
    struct buf t;
    buf_init(&t, alloc_heap());
    str landing = pr_landing(s);
    buf_format(&t, "%.*s's batch", (int)landing.len, landing.ptr);
    if (s->target_url.len == 0) {
        buf_put(out, buf_str(&t));
    } else {
        sproto_link(buf_str(&t), buf_str(&s->target_url), out);
    }
    buf_drop(&t);
}

// --- What a delivery job's log says of each PC ----------------------------------------------------

// Whether a line printed for a PC is its own word of not running the installer to the end there.
static bool pr_gave_up(str line) {
    return str_starts_with(line, STR("SSH exit ")) || str_starts_with(line, STR("not reachable")) ||
           str_starts_with(line, STR("still not reachable"));
}

// The release of tool a line of a PC's at-update says it took, "" for none.
static str pr_took_release(str t, str tool) {
    str m[3] = {0};
    if (pr_match_groups(pr_pattern_upgraded_line, t, m, 3) && str_eq(m[1], tool)) {
        return m[2];
    }
    if (pr_match_groups(pr_pattern_install_line, t, m, 3) && str_eq(m[1], tool)) {
        return m[2];
    }
    if (pr_match_groups(pr_pattern_step_line, t, m, 3) && str_eq(m[1], tool)) {
        str before;
        str to;
        if (pr_cut(m[2], STR(" -> "), &before, &to)) {
            return to;
        }
        str tag;
        if (pr_strip_suffix(m[2], STR(", unchanged"), &tag)) {
            return tag;
        }
    }
    return STR("");
}

// One line said for a PC, read into its word; err is the PC's first "error: " line.
static void pr_pc_line(struct pr_pc_word *w, str t, bool wake, str repo, str tool) {
    w->lines++;
    str rest;
    if (str_starts_with(t, STR("checked out and not reachable"))) {
        w->away = true;
    } else if (pr_gave_up(t) || (wake && str_starts_with(t, STR("SSH exit ")))) {
        pr_buf_set(&w->failed, t);
    } else if (str_eq(t, STR("up to date"))) {
        w->up_to_date = true;
    } else if (pr_strip_prefix(t, STR("error: "), &rest) && w->err.len == 0) {
        pr_buf_set(&w->err, rest);
    }
    str m[5] = {0};
    if (pr_match_groups(pr_pattern_answer_line, t, m, 5) && pr_equal_fold(m[1], repo)) {
        w->answered = true;
        pr_buf_set(&w->answer_tag, m[2]);
        pr_buf_set(&w->refused, STR(""));
        if (!str_eq(m[3], STR("ok"))) {
            str why = pr_trim(m[4]);
            pr_buf_set(&w->refused, why.len == 0 ? STR("at-update said it failed, without why") : why);
        }
    }
    str v = pr_took_release(t, tool);
    if (v.len > 0) {
        pr_buf_set(&w->version, v);
    }
}

void pr_delivery_words(str log, const struct buf *pcs, size_t count, str tool, str repo, struct pr_pc_word *out) {
    struct buf prefix;
    buf_init(&prefix, alloc_heap());
    for (;;) {
        str line = log;
        str after = STR("");
        bool more = pr_cut(log, STR("\n"), &line, &after);
        while (line.len > 0 && line.ptr[line.len - 1] == '\r') {
            line.len--;
        }
        // Forgejo stamps each line with the time it was printed.
        str stamp;
        str rest;
        struct date_moment at;
        if (pr_cut(line, STR(" "), &stamp, &rest) && date_rfc3339_parse(stamp, &at)) {
            line = rest;
        }
        for (size_t i = 0; i < count; i++) {
            str pc = buf_str(&pcs[i]);
            bool wake = false;
            buf_clear(&prefix);
            buf_put(&prefix, pc);
            buf_put(&prefix, STR(": "));
            str found;
            bool has = pr_strip_prefix(line, buf_str(&prefix), &found);
            buf_clear(&prefix);
            buf_put(&prefix, pc);
            buf_put(&prefix, STR(" wake "));
            str woke;
            if (!has && pr_strip_prefix(line, buf_str(&prefix), &woke)) {
                str mac;
                wake = pr_cut(woke, STR(": "), &mac, &found);
                has = wake;
            }
            if (!has) {
                continue;
            }
            str t = pr_trim(found);
            if (t.len == 0) {
                continue;
            }
            out[i].seen = true;
            pr_pc_line(&out[i], t, wake, repo, tool);
        }
        if (!more) {
            break;
        }
        log = after;
    }
    buf_drop(&prefix);
    for (size_t i = 0; i < count; i++) {
        // The PC's own error says why, where the job's word is only its exit.
        if (str_starts_with(buf_str(&out[i].failed), STR("SSH exit ")) && out[i].err.len > 0) {
            pr_buf_set(&out[i].failed, buf_str(&out[i].err));
        }
    }
}

void pr_pc_words_drop(struct pr_pc_word *w, size_t count) {
    for (size_t i = 0; i < count; i++) {
        buf_drop(&w[i].version);
        buf_drop(&w[i].failed);
        buf_drop(&w[i].answer_tag);
        buf_drop(&w[i].refused);
        buf_drop(&w[i].err);
        w[i] = (struct pr_pc_word){0};
    }
}

// --- What at-update installed (AU-11) and what a PC's installer said (AHT-231) --------------------

void pr_installs_drop(struct pr_installs *l) {
    for (size_t i = 0; i < l->len; i++) {
        buf_drop(&l->items[i].tool);
        buf_drop(&l->items[i].repo);
        buf_drop(&l->items[i].tag);
    }
    ALLOC_DROP(alloc_heap(), l->items, l->cap);
    *l = (struct pr_installs){0};
}

const struct pr_install *pr_installed_of(const struct pr_installs *l, str repo) {
    for (size_t i = 0; i < l->len; i++) {
        if (str_eq(buf_str(&l->items[i].repo), repo)) {
            return &l->items[i];
        }
    }
    return nullptr;
}

// A new install at the end of l, owning nothing yet.
static struct pr_install *pr_installs_push(struct pr_installs *l) {
    if (l->len == l->cap) {
        size_t cap = l->cap == 0 ? 8 : l->cap * 2;
        l->items = l->items == nullptr ? ALLOC(alloc_heap(), typeof(*l->items), cap)
                   : ALLOC_RESIZE(alloc_heap(), l->items, l->cap, cap);
        l->cap = cap;
    }
    if (l->items == nullptr) {
        fault("pr: no room for an install");
    }
    struct pr_install *it = &l->items[l->len++];
    *it = (struct pr_install){0};
    return it;
}

// An app's field as a string, "" where it has none or another kind.
static str pr_toml_string(toml_datum_t app, const char *key) {
    if (app.type != TOML_TABLE) {
        return STR("");
    }
    toml_datum_t v = toml_get(app, key);
    if (v.type != TOML_STRING) {
        return STR("");
    }
    return (str){.ptr = v.u.str.ptr, .len = (size_t)v.u.str.len};
}

enum status pr_parse_list(str text, struct pr_installs *out, struct pr_error *err) {
    toml_result_t r = toml_parse(text.len == 0 ? "" : text.ptr, (int)text.len);
    if (!r.ok) {
        pr_fail(err, pr_other, "at-update list: %s", r.errmsg);
        toml_free(r);
        return status_failed;
    }
    // The table's keys in order, as the toml crate's map keeps them.
    int32_t n = r.toptab.u.tab.size;
    int32_t *order = ALLOC_ZEROED(alloc_heap(), int32_t, n > 0 ? (size_t)n : 1);
    for (int32_t i = 0; i < n; i++) {
        order[i] = i;
    }
    for (int32_t i = 1; i < n; i++) {
        for (int32_t k = i; k > 0; k--) {
            str a = {.ptr = r.toptab.u.tab.key[order[k - 1]], .len = (size_t)r.toptab.u.tab.len[order[k - 1]]};
            str b = {.ptr = r.toptab.u.tab.key[order[k]], .len = (size_t)r.toptab.u.tab.len[order[k]]};
            if (str_compare(a, b) <= 0) {
                break;
            }
            int32_t t = order[k];
            order[k] = order[k - 1];
            order[k - 1] = t;
        }
    }
    for (int32_t i = 0; i < n; i++) {
        int32_t at = order[i];
        str tool = {.ptr = r.toptab.u.tab.key[at], .len = (size_t)r.toptab.u.tab.len[at]};
        toml_datum_t app = r.toptab.u.tab.value[at];
        str repo = pr_toml_string(app, "repo");
        struct pr_install *it = (struct pr_install *)pr_installed_of(out, repo);
        if (it == nullptr) {
            it = pr_installs_push(out);
        }
        pr_buf_set(&it->tool, tool);
        pr_buf_set(&it->repo, repo);
        pr_buf_set(&it->tag, pr_toml_string(app, "tag"));
    }
    ALLOC_DROP(alloc_heap(), order, n > 0 ? (size_t)n : 1);
    toml_free(r);
    return status_ok;
}

enum status pr_read_installed(struct pr_installs *out, struct pr_error *err) {
    (void)out;
    // Starting at-update to ask it isn't ported: a program here starts no outsider (kb
    // c-world-serialization-and-cli). strip-owner's caller says what is installed instead.
    pr_fail(err, pr_other,
            "at-update list: reading what at-update installed isn't in the C pr; give the look an installed "
            "function of its own");
    return status_failed;
}

bool pr_install_source(str source) {
    return str_eq(source, STR("at-update"));
}

void pr_pc_reports_drop(struct pr_pc_reports *l) {
    for (size_t i = 0; i < l->len; i++) {
        buf_drop(&l->items[i].pc);
        buf_drop(&l->items[i].version);
        buf_drop(&l->items[i].failed);
    }
    ALLOC_DROP(alloc_heap(), l->items, l->cap);
    *l = (struct pr_pc_reports){0};
}

void pr_apply_reports_drop(struct pr_apply_reports *l) {
    for (size_t i = 0; i < l->len; i++) {
        buf_drop(&l->items[i].action);
        buf_drop(&l->items[i].reason);
        buf_drop(&l->items[i].to);
    }
    ALLOC_DROP(alloc_heap(), l->items, l->cap);
    *l = (struct pr_apply_reports){0};
}

bool pr_pc_report_of(const struct pr_pc_message *m, str tool, struct pr_pc_report *out) {
    if (!pr_install_source(m->source) || m->machine.len == 0) {
        return false;
    }
    *out = (struct pr_pc_report){.pc = pr_buf_of(m->machine), .at = m->at};
    buf_init(&out->version, alloc_heap());
    buf_init(&out->failed, alloc_heap());
    str v;
    if (str_eq(m->type, STR("tool")) && str_eq(m->action, STR("upgraded")) && str_eq(m->name, tool) &&
        m->to.len > 0) {
        buf_put(&out->version, m->to);
        return true;
    }
    struct buf prefix;
    buf_init(&prefix, alloc_heap());
    buf_put(&prefix, tool);
    buf_put_byte(&prefix, ' ');
    bool installed = str_eq(m->type, STR("tool")) && str_eq(m->action, STR("installed")) &&
                     pr_strip_prefix(m->name, buf_str(&prefix), &v);
    if (installed) {
        buf_put(&out->version, v);
    }
    buf_clear(&prefix);
    buf_put(&prefix, STR("tool "));
    buf_put(&prefix, tool);
    buf_put(&prefix, STR(": "));
    bool failed = !installed && str_eq(m->type, STR("machine")) && str_eq(m->action, STR(PR_REPORT_FAILED)) &&
                  pr_strip_prefix(m->reason, buf_str(&prefix), &v);
    if (failed) {
        buf_put(&out->failed, v);
    }
    buf_drop(&prefix);
    if (!installed && !failed) {
        buf_drop(&out->pc);
        buf_drop(&out->version);
        buf_drop(&out->failed);
        *out = (struct pr_pc_report){0};
        return false;
    }
    return true;
}
