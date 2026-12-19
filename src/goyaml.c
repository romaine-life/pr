// What skipped.go asks of gopkg.in/yaml.v3 (goyaml.rs): yaml.Unmarshal of a workflow file into its
// workflowDoc (jobs, each with a name, an `if` and `needs` kept as yaml.Node, and a `uses`).
// go-yaml is a port of libyaml, so the file is read by libyaml itself into go-yaml's nodes, then
// decoded by go-yaml's own rules for these types: its tags and resolution of plain scalars, null
// leaving a string as it was, duplicate keys refused, merge keys, aliases, and its error wording
// ("yaml: line N: ...", "yaml: unmarshal errors:\n  line N: cannot unmarshal ...").
//
// Not carried over: go-yaml's comment scanning (it keeps comments on nodes, which skipped.go never
// reads) and its excessive-aliasing guard.
#include "internal.h"

#include "base/codec.h"

#include <string.h>

#include <yaml.h>

#define PR_STR_TAG "!!str"
#define PR_SEQ_TAG "!!seq"
#define PR_MAP_TAG "!!map"
#define PR_NULL_TAG "!!null"
#define PR_BOOL_TAG "!!bool"
#define PR_INT_TAG "!!int"
#define PR_FLOAT_TAG "!!float"
#define PR_BINARY_TAG "!!binary"
#define PR_MERGE_TAG "!!merge"
#define PR_LONG_PREFIX "tag:yaml.org,2002:"

#define PR_STYLE_TAGGED 1U
#define PR_STYLE_DOUBLE 2U
#define PR_STYLE_SINGLE 4U
#define PR_STYLE_LITERAL 8U
#define PR_STYLE_FOLDED 16U

#define PR_PAST_END "yaml: attempted to go past the end of stream; corrupted value?"
#define PR_WANT_MAP "yaml: map merge requires map or sequence of maps as the value"

// --- Nodes ------------------------------------------------------------------------------------------

static const struct pr_yaml_node pr_no_node = {.alias = PR_YAML_NONE};

const struct pr_yaml_node *pr_workflow_node(const struct pr_workflow *w, size_t id) {
    return id == PR_YAML_NONE || id >= w->node_count ? &pr_no_node : &w->nodes[id];
}

// go-yaml's shortTag, appended.
static void pr_short_tag(str tag, struct buf *out) {
    str rest;
    if (tag.len > 0 && pr_strip_prefix(tag, STR(PR_LONG_PREFIX), &rest)) {
        buf_put(out, STR("!!"));
        buf_put(out, rest);
        return;
    }
    buf_put(out, tag);
}

static bool pr_short_tag_is(str tag, str want) {
    struct buf b;
    buf_init(&b, alloc_heap());
    pr_short_tag(tag, &b);
    bool is = str_eq(buf_str(&b), want);
    buf_drop(&b);
    return is;
}

static bool pr_no_tag(str tag) {
    return tag.len == 0 || str_eq(tag, STR("!"));
}

static bool pr_indicated_string(const struct pr_yaml_node *n) {
    return n->kind == pr_yaml_scalar &&
           (pr_short_tag_is(buf_str(&n->tag), STR(PR_STR_TAG)) ||
            (pr_no_tag(buf_str(&n->tag)) &&
             (n->style & (PR_STYLE_SINGLE | PR_STYLE_DOUBLE | PR_STYLE_LITERAL | PR_STYLE_FOLDED)) != 0));
}

// --- Go's strconv, as far as resolve asks --------------------------------------------------------------

static int pr_digit_value(char c) {
    if (c >= '0' && c <= '9') {
        return c - '0';
    }
    if (c >= 'a' && c <= 'z') {
        return c - 'a' + 10;
    }
    if (c >= 'A' && c <= 'Z') {
        return c - 'A' + 10;
    }
    return 99;
}

static char pr_lower_byte(char c) {
    return c >= 'A' && c <= 'Z' ? (char)(c - 'A' + 'a') : c;
}

// Go's strconv.ParseUint(s, base, 64) of s without underscores: whether it reads, *n its value.
static bool pr_go_uint(str s, int base, uint64_t *n) {
    if (s.len == 0) {
        return false;
    }
    if (base == 0) {
        base = 10;
        if (s.ptr[0] == '0') {
            char c = s.len >= 3 ? pr_lower_byte(s.ptr[1]) : 0;
            if (c == 'b' || c == 'o' || c == 'x') {
                base = c == 'b' ? 2 : c == 'o' ? 8 : 16;
                s = str_slice(s, 2, s.len);
            } else {
                base = 8;
                s = str_slice(s, 1, s.len);
            }
        }
    }
    uint64_t v = 0;
    for (size_t i = 0; i < s.len; i++) {
        int d = pr_digit_value(s.ptr[i]);
        if (d >= base) {
            return false;
        }
        if (v > (UINT64_MAX - (uint64_t)d) / (uint64_t)base) {
            return false;
        }
        v = v * (uint64_t)base + (uint64_t)d;
    }
    *n = v;
    return true;
}

// Go's strconv.ParseInt(s, base, 64) of s without underscores: whether it reads.
static bool pr_go_int(str s, int base) {
    if (s.len == 0) {
        return false;
    }
    bool negative = false;
    if (s.ptr[0] == '+' || s.ptr[0] == '-') {
        negative = s.ptr[0] == '-';
        s = str_slice(s, 1, s.len);
    }
    uint64_t n = 0;
    if (!pr_go_uint(s, base, &n)) {
        return false;
    }
    uint64_t cutoff = (uint64_t)1 << 63U;
    return negative ? n <= cutoff : n < cutoff;
}

// The smallest decimal that overflows a float64 (2^1024 - 2^970), its 309 digits less the zeros
// after them: Go's ParseFloat answers ErrRange from there up.
static const char pr_float_limit[] = "17976931348623158079372897140530341507993413271003782693617377898044496829276475094664"
                                     "90179775872070963302864166928879109465555478519404026306574886715058206819089020007"
                                     "08383676273854845817711531764475730270069855571366959622842914819860834936475292719"
                                     "074168444365510704342711559699508093042880177904174497792";

// Go's underscoreOK: an underscore only between digits, or between a base prefix and a digit.
static bool pr_underscores_ok(str s) {
    char saw = '^';
    size_t i = 0;
    if (s.len >= 1 && (s.ptr[0] == '-' || s.ptr[0] == '+')) {
        s = str_slice(s, 1, s.len);
    }
    bool hex = false;
    if (s.len >= 2 && s.ptr[0] == '0' &&
        (pr_lower_byte(s.ptr[1]) == 'b' || pr_lower_byte(s.ptr[1]) == 'o' || pr_lower_byte(s.ptr[1]) == 'x')) {
        i = 2;
        saw = '0';
        hex = pr_lower_byte(s.ptr[1]) == 'x';
    }
    for (; i < s.len; i++) {
        char c = s.ptr[i];
        if ((c >= '0' && c <= '9') || (hex && pr_digit_value(c) < 16)) {
            saw = '0';
            continue;
        }
        if (c == '_') {
            if (saw != '0') {
                return false;
            }
            saw = '_';
            continue;
        }
        if (saw == '_') {
            return false;
        }
        saw = '!';
    }
    return saw != '_';
}

// Go's strconv.ParseFloat(s, 64) of a decimal: whether it reads without overflowing. (resolve asks
// only of decimals: of a value that starts with '.', and of one its float pattern matched.)
static bool pr_go_float(str s) {
    size_t i = 0;
    if (s.len > 0 && (s.ptr[0] == '+' || s.ptr[0] == '-')) {
        i = 1;
    }
    // The significant digits, and where the point falls among them.
    struct buf digits;
    buf_init(&digits, alloc_heap());
    bool any = false;
    bool point = false;
    bool underscores = false;
    int64_t point_at = 0;
    for (; i < s.len; i++) {
        char c = s.ptr[i];
        if (c == '_') {
            underscores = true;
        } else if (c == '.' && !point) {
            point = true;
        } else if (c >= '0' && c <= '9') {
            any = true;
            if (digits.len > 0 || c != '0') {
                buf_put_byte(&digits, c);
                point_at += point ? 0 : 1;
            } else if (point) {
                point_at--;
            }
        } else {
            break;
        }
    }
    int64_t exp = 0;
    bool ok = any;
    if (ok && i < s.len && (s.ptr[i] == 'e' || s.ptr[i] == 'E')) {
        i++;
        bool negative = false;
        if (i < s.len && (s.ptr[i] == '+' || s.ptr[i] == '-')) {
            negative = s.ptr[i] == '-';
            i++;
        }
        bool exp_digits = false;
        for (; i < s.len; i++) {
            char c = s.ptr[i];
            if (c == '_') {
                underscores = true;
            } else if (c >= '0' && c <= '9') {
                exp_digits = true;
                exp = exp < 100000 ? exp * 10 + (c - '0') : exp;
            } else {
                break;
            }
        }
        ok = exp_digits;
        exp = negative ? -exp : exp;
    }
    ok = ok && i == s.len && (!underscores || pr_underscores_ok(s));
    if (ok && digits.len > 0) {
        // The value is 0.<digits> times 10 to the power e.
        int64_t e = point_at + exp;
        str limit = STR(pr_float_limit);
        if (e > 309) {
            ok = false;
        } else if (e == 309) {
            str d = buf_str(&digits);
            size_t k = 0;
            while (k < d.len && k < limit.len && d.ptr[k] == limit.ptr[k]) {
                k++;
            }
            bool below = k < limit.len && (k == d.len || d.ptr[k] < limit.ptr[k]);
            if (k == limit.len) {
                below = false; // the limit itself, or more
            }
            ok = below;
        }
    }
    buf_drop(&digits);
    return ok;
}

// Go's ^[-+]?(\.[0-9]+|[0-9]+(\.[0-9]*)?)([eE][-+]?[0-9]+)?$, go-yaml's float pattern.
static bool pr_float_pattern(str s) {
    size_t i = 0;
    if (i < s.len && (s.ptr[i] == '+' || s.ptr[i] == '-')) {
        i++;
    }
    size_t d = i;
    while (i < s.len && s.ptr[i] >= '0' && s.ptr[i] <= '9') {
        i++;
    }
    bool whole = i > d;
    if (i < s.len && s.ptr[i] == '.') {
        i++;
        size_t f = i;
        while (i < s.len && s.ptr[i] >= '0' && s.ptr[i] <= '9') {
            i++;
        }
        if (!whole && i == f) {
            return false;
        }
    } else if (!whole) {
        return false;
    }
    if (i < s.len && (s.ptr[i] == 'e' || s.ptr[i] == 'E')) {
        i++;
        if (i < s.len && (s.ptr[i] == '+' || s.ptr[i] == '-')) {
            i++;
        }
        size_t e = i;
        while (i < s.len && s.ptr[i] >= '0' && s.ptr[i] <= '9') {
            i++;
        }
        if (i == e) {
            return false;
        }
    }
    return i == s.len;
}

static bool pr_one_of(str s, const char *const *list, size_t count) {
    for (size_t i = 0; i < count; i++) {
        if (str_eq(s, str_from(list[i]))) {
            return true;
        }
    }
    return false;
}

static bool pr_resolvable(str short_tag) {
    static const char *const tags[] = {"", PR_STR_TAG, PR_BOOL_TAG, PR_INT_TAG, PR_FLOAT_TAG, PR_NULL_TAG,
                                       "!!timestamp"};
    return pr_one_of(short_tag, tags, sizeof tags / sizeof tags[0]);
}

// go-yaml's resolve: a plain scalar's tag, appended to out, and whether it is null.
static bool pr_resolve(str tag, str value, struct buf *out) {
    struct buf t;
    buf_init(&t, alloc_heap());
    pr_short_tag(tag, &t);
    str st = buf_str(&t);
    str answer = STR(PR_STR_TAG);
    bool null = false;
    if (!pr_resolvable(st)) {
        buf_put(out, st);
        buf_drop(&t);
        return false;
    }
    char hint = 0;
    if (value.len == 0) {
        hint = 'N';
    } else {
        char c = value.ptr[0];
        if (c == '+' || c == '-') {
            hint = 'S';
        } else if (c >= '0' && c <= '9') {
            hint = 'D';
        } else if (pr_contains(STR("yYnNtTfFoO~"), (str){.ptr = &value.ptr[0], .len = 1})) {
            hint = 'M';
        } else if (c == '.') {
            hint = '.';
        }
    }
    static const char *const bools[] = {"true", "True", "TRUE", "false", "False", "FALSE"};
    static const char *const nulls[] = {"", "~", "null", "Null", "NULL"};
    static const char *const floats[] = {".nan", ".NaN", ".NAN", ".inf",  ".Inf",  ".INF",
                                         "+.inf", "+.Inf", "+.INF", "-.inf", "-.Inf", "-.INF"};
    if (hint != 0 && !str_eq(st, STR(PR_STR_TAG)) && !str_eq(st, STR(PR_BINARY_TAG))) {
        if (pr_one_of(value, bools, sizeof bools / sizeof bools[0])) {
            answer = STR(PR_BOOL_TAG);
        } else if (pr_one_of(value, nulls, sizeof nulls / sizeof nulls[0])) {
            answer = STR(PR_NULL_TAG);
            null = true;
        } else if (pr_one_of(value, floats, sizeof floats / sizeof floats[0]) ||
                   (hint == '.' && pr_go_float(value))) {
            // Go looks "<<" up between the two, which neither can be.
            answer = STR(PR_FLOAT_TAG);
        } else if (str_eq(value, STR("<<"))) {
            answer = STR(PR_MERGE_TAG);
        } else if (hint == 'D' || hint == 'S') {
            struct buf plain;
            buf_init(&plain, alloc_heap());
            for (size_t i = 0; i < value.len; i++) {
                if (value.ptr[i] != '_') {
                    buf_put_byte(&plain, value.ptr[i]);
                }
            }
            str p = buf_str(&plain);
            uint64_t ignored = 0;
            if (pr_go_int(p, 0) || pr_go_uint(p, 0, &ignored)) {
                answer = STR(PR_INT_TAG);
            } else if (pr_float_pattern(p) && pr_go_float(p)) {
                answer = STR(PR_FLOAT_TAG);
            } else {
                static const char *const prefixes[] = {"0b", "-0b", "0o", "-0o"};
                for (size_t k = 0; k < 4; k++) {
                    str rest;
                    if (!pr_strip_prefix(p, str_from(prefixes[k]), &rest)) {
                        continue;
                    }
                    struct buf n;
                    buf_init(&n, alloc_heap());
                    if (prefixes[k][0] == '-') {
                        buf_put_byte(&n, '-');
                    }
                    buf_put(&n, rest);
                    if (pr_go_int(buf_str(&n), k < 2 ? 2 : 8)) {
                        answer = STR(PR_INT_TAG);
                    }
                    buf_drop(&n);
                    break;
                }
            }
            buf_drop(&plain);
        }
    }
    buf_put(out, answer);
    buf_drop(&t);
    return null;
}

// A node's tag as go-yaml's shortTag method gives it, appended.
static void pr_node_tag(const struct pr_workflow *w, const struct pr_yaml_node *n, struct buf *out) {
    if (pr_indicated_string(n)) {
        buf_put(out, STR(PR_STR_TAG));
        return;
    }
    if (pr_no_tag(buf_str(&n->tag))) {
        switch (n->kind) {
        case pr_yaml_mapping:
            buf_put(out, STR(PR_MAP_TAG));
            return;
        case pr_yaml_sequence:
            buf_put(out, STR(PR_SEQ_TAG));
            return;
        case pr_yaml_alias:
            if (n->alias != PR_YAML_NONE) {
                pr_node_tag(w, pr_workflow_node(w, n->alias), out);
            }
            return;
        case pr_yaml_scalar:
            (void)pr_resolve(STR(""), buf_str(&n->value), out);
            return;
        case pr_yaml_zero:
        case pr_yaml_document:
            return;
        }
    }
    pr_short_tag(buf_str(&n->tag), out);
}

static bool pr_node_tag_is(const struct pr_workflow *w, const struct pr_yaml_node *n, str want) {
    struct buf b;
    buf_init(&b, alloc_heap());
    pr_node_tag(w, n, &b);
    bool is = str_eq(buf_str(&b), want);
    buf_drop(&b);
    return is;
}

// --- The parse ------------------------------------------------------------------------------------

// A libyaml parse, read event by event as go-yaml's parser reads it, into the doc's nodes.
struct pr_yaml_parser {
    yaml_parser_t parser;
    yaml_event_t event;
    bool has_event;
    struct buf input;
    struct pr_workflow *doc;
    struct forgejo_strings anchor_names;
    size_t *anchor_ids;
    size_t anchor_cap;
    struct buf *err;
};

static str pr_c_text(const yaml_char_t *p) {
    return p == nullptr ? STR("") : str_from((const char *)p);
}

// go-yaml's fail: the error's line, scanner errors counted from 1.
static void pr_yaml_fail(struct pr_yaml_parser *p) {
    bool scanner = p->parser.error == YAML_SCANNER_ERROR;
    int64_t line = 0;
    if (p->parser.context_mark.line != 0) {
        line = (int64_t)p->parser.context_mark.line + (scanner ? 1 : 0);
    } else if (p->parser.problem_mark.line != 0) {
        line = (int64_t)p->parser.problem_mark.line + (scanner ? 1 : 0);
    }
    buf_put(p->err, STR("yaml: "));
    if (line != 0) {
        buf_format(p->err, "line %lld: ", (long long)line);
    }
    str problem = p->parser.problem == nullptr ? STR("") : str_from(p->parser.problem);
    buf_put(p->err, problem.len == 0 ? STR("unknown problem parsing YAML content") : problem);
}

static bool pr_yaml_read(struct pr_yaml_parser *p) {
    if (yaml_parser_parse(&p->parser, &p->event) == 0 || p->parser.error != YAML_NO_ERROR) {
        pr_yaml_fail(p);
        return false;
    }
    p->has_event = true;
    return true;
}

static bool pr_yaml_peek(struct pr_yaml_parser *p, yaml_event_type_t *type) {
    if (!p->has_event && !pr_yaml_read(p)) {
        return false;
    }
    *type = p->event.type;
    return true;
}

static bool pr_yaml_expect(struct pr_yaml_parser *p, yaml_event_type_t e) {
    if (!p->has_event && !pr_yaml_read(p)) {
        return false;
    }
    if (p->event.type == YAML_STREAM_END_EVENT) {
        buf_put(p->err, STR(PR_PAST_END));
        return false;
    }
    if (p->event.type != e) {
        pr_yaml_fail(p);
        return false;
    }
    yaml_event_delete(&p->event);
    p->has_event = false;
    return true;
}

// A new node in the doc, its tag as go-yaml's node gives it; its id.
static size_t pr_yaml_node(struct pr_yaml_parser *p, enum pr_yaml_kind kind, str default_tag, str tag, str value) {
    struct pr_workflow *w = p->doc;
    if (w->node_count == w->node_cap) {
        size_t cap = w->node_cap == 0 ? 16 : w->node_cap * 2;
        w->nodes = w->nodes == nullptr ? ALLOC(alloc_heap(), struct pr_yaml_node, cap)
                                       : ALLOC_RESIZE(alloc_heap(), w->nodes, w->node_cap, cap);
        w->node_cap = cap;
    }
    size_t id = w->node_count++;
    struct pr_yaml_node *n = &w->nodes[id];
    *n = (struct pr_yaml_node){.kind = kind, .alias = PR_YAML_NONE};
    buf_init(&n->tag, alloc_heap());
    buf_init(&n->value, alloc_heap());
    if (!pr_no_tag(tag)) {
        n->style = PR_STYLE_TAGGED;
        pr_short_tag(tag, &n->tag);
    } else if (default_tag.len > 0) {
        buf_put(&n->tag, default_tag);
    } else if (kind == pr_yaml_scalar) {
        (void)pr_resolve(STR(""), value, &n->tag);
    }
    buf_put(&n->value, value);
    n->line = (int64_t)p->event.start_mark.line + 1;
    return id;
}

static void pr_yaml_anchor(struct pr_yaml_parser *p, size_t id, const yaml_char_t *anchor) {
    if (anchor == nullptr) {
        return;
    }
    str name = pr_c_text(anchor);
    for (size_t i = 0; i < p->anchor_names.len; i++) {
        if (str_eq(buf_str(&p->anchor_names.items[i]), name)) {
            p->anchor_ids[i] = id;
            return;
        }
    }
    struct buf *b = DECL_PUSH(p->anchor_names, alloc_heap());
    *b = pr_buf_of(name);
    if (p->anchor_names.len > p->anchor_cap) {
        size_t cap = p->anchor_cap == 0 ? 8 : p->anchor_cap * 2;
        p->anchor_ids = p->anchor_ids == nullptr ? ALLOC(alloc_heap(), size_t, cap)
                                                 : ALLOC_RESIZE(alloc_heap(), p->anchor_ids, p->anchor_cap, cap);
        p->anchor_cap = cap;
    }
    p->anchor_ids[p->anchor_names.len - 1] = id;
}

static void pr_yaml_add_child(struct pr_workflow *w, size_t parent, size_t child) {
    struct pr_yaml_node *n = &w->nodes[parent];
    if (n->content_len == n->content_cap) {
        size_t cap = n->content_cap == 0 ? 4 : n->content_cap * 2;
        n->content = n->content == nullptr ? ALLOC(alloc_heap(), size_t, cap)
                                           : ALLOC_RESIZE(alloc_heap(), n->content, n->content_cap, cap);
        n->content_cap = cap;
    }
    n->content[n->content_len++] = child;
}

// One node and what is under it, its id into *id; PR_YAML_NONE at the stream's end.
static bool pr_yaml_parse(struct pr_yaml_parser *p, size_t *id);

static bool pr_yaml_child(struct pr_yaml_parser *p, size_t parent) {
    size_t id = PR_YAML_NONE;
    if (!pr_yaml_parse(p, &id)) {
        return false;
    }
    if (id == PR_YAML_NONE) {
        buf_put(p->err, STR(PR_PAST_END));
        return false;
    }
    pr_yaml_add_child(p->doc, parent, id);
    return true;
}

static bool pr_yaml_parse(struct pr_yaml_parser *p, size_t *id) {
    yaml_event_type_t type = YAML_NO_EVENT;
    if (!pr_yaml_peek(p, &type)) {
        return false;
    }
    switch (type) {
    case YAML_SCALAR_EVENT: {
        const yaml_event_t *e = &p->event;
        uint32_t style = 0;
        switch (e->data.scalar.style) {
        case YAML_DOUBLE_QUOTED_SCALAR_STYLE:
            style = PR_STYLE_DOUBLE;
            break;
        case YAML_SINGLE_QUOTED_SCALAR_STYLE:
            style = PR_STYLE_SINGLE;
            break;
        case YAML_LITERAL_SCALAR_STYLE:
            style = PR_STYLE_LITERAL;
            break;
        case YAML_FOLDED_SCALAR_STYLE:
            style = PR_STYLE_FOLDED;
            break;
        case YAML_ANY_SCALAR_STYLE:
        case YAML_PLAIN_SCALAR_STYLE:
            break;
        }
        str value = {(const char *)e->data.scalar.value, e->data.scalar.length};
        str default_tag = STR("");
        if (style != 0) {
            default_tag = STR(PR_STR_TAG);
        } else if (str_eq(value, STR("<<"))) {
            default_tag = STR(PR_MERGE_TAG);
        }
        *id = pr_yaml_node(p, pr_yaml_scalar, default_tag, pr_c_text(e->data.scalar.tag), value);
        p->doc->nodes[*id].style |= style;
        pr_yaml_anchor(p, *id, e->data.scalar.anchor);
        return pr_yaml_expect(p, YAML_SCALAR_EVENT);
    }
    case YAML_ALIAS_EVENT: {
        str anchor = pr_c_text(p->event.data.alias.anchor);
        *id = pr_yaml_node(p, pr_yaml_alias, STR(""), STR(""), anchor);
        size_t target = PR_YAML_NONE;
        for (size_t i = 0; i < p->anchor_names.len; i++) {
            if (str_eq(buf_str(&p->anchor_names.items[i]), anchor)) {
                target = p->anchor_ids[i];
            }
        }
        if (target == PR_YAML_NONE) {
            buf_format(p->err, "yaml: unknown anchor '%.*s' referenced", (int)anchor.len, anchor.ptr);
            return false;
        }
        p->doc->nodes[*id].alias = target;
        return pr_yaml_expect(p, YAML_ALIAS_EVENT);
    }
    case YAML_MAPPING_START_EVENT:
    case YAML_SEQUENCE_START_EVENT: {
        bool mapping = type == YAML_MAPPING_START_EVENT;
        const yaml_char_t *tag = mapping ? p->event.data.mapping_start.tag : p->event.data.sequence_start.tag;
        const yaml_char_t *anchor = mapping ? p->event.data.mapping_start.anchor : p->event.data.sequence_start.anchor;
        *id = pr_yaml_node(p, mapping ? pr_yaml_mapping : pr_yaml_sequence,
                           mapping ? STR(PR_MAP_TAG) : STR(PR_SEQ_TAG), pr_c_text(tag), STR(""));
        pr_yaml_anchor(p, *id, anchor);
        if (!pr_yaml_expect(p, type)) {
            return false;
        }
        yaml_event_type_t end = mapping ? YAML_MAPPING_END_EVENT : YAML_SEQUENCE_END_EVENT;
        for (;;) {
            yaml_event_type_t next = YAML_NO_EVENT;
            if (!pr_yaml_peek(p, &next)) {
                return false;
            }
            if (next == end) {
                break;
            }
            if (!pr_yaml_child(p, *id) || (mapping && !pr_yaml_child(p, *id))) {
                return false;
            }
        }
        return pr_yaml_expect(p, end);
    }
    case YAML_DOCUMENT_START_EVENT:
        *id = pr_yaml_node(p, pr_yaml_document, STR(""), STR(""), STR(""));
        return pr_yaml_expect(p, YAML_DOCUMENT_START_EVENT) && pr_yaml_child(p, *id) &&
               pr_yaml_expect(p, YAML_DOCUMENT_END_EVENT);
    case YAML_STREAM_END_EVENT:
        *id = PR_YAML_NONE;
        return true;
    case YAML_NO_EVENT:
    case YAML_STREAM_START_EVENT:
    case YAML_DOCUMENT_END_EVENT:
    case YAML_SEQUENCE_END_EVENT:
    case YAML_MAPPING_END_EVENT:
        break;
    }
    buf_put(p->err, STR("yaml: internal error: attempted to parse unknown event"));
    return false;
}

// --- The decode -------------------------------------------------------------------------------------

// A target go-yaml decodes into.
enum pr_target : uint8_t {
    pr_target_doc,
    pr_target_jobs,
    pr_target_job,
    pr_target_str,
};

static const char *pr_target_go(enum pr_target t) {
    switch (t) {
    case pr_target_doc:
        return "pr.workflowDoc";
    case pr_target_jobs:
        return "map[string]pr.workflowJob";
    case pr_target_job:
        return "pr.workflowJob";
    case pr_target_str:
        return "string";
    }
    return "";
}

// A value being decoded into: the doc (its jobs), a job, or a string.
struct pr_out_value {
    enum pr_target target;
    struct pr_workflow *doc;
    struct pr_workflow_job *job;
    struct buf *s;
};

// A set of keys merged in, as "<tag>:<value>".
struct pr_merged {
    struct forgejo_strings keys;
};

static bool pr_merged_has(const struct pr_merged *m, str key) {
    for (size_t i = 0; i < m->keys.len; i++) {
        if (str_eq(buf_str(&m->keys.items[i]), key)) {
            return true;
        }
    }
    return false;
}

static bool pr_merged_has_str(const struct pr_merged *m, str name) {
    struct buf k;
    buf_init(&k, alloc_heap());
    buf_put(&k, STR(PR_STR_TAG ":"));
    buf_put(&k, name);
    bool has = pr_merged_has(m, buf_str(&k));
    buf_drop(&k);
    return has;
}

// go-yaml's decoder for the workflow types.
struct pr_decoder {
    struct pr_workflow *w;
    struct forgejo_strings terrors;
    size_t *aliases; // ids, a stack
    size_t alias_count;
    size_t alias_cap;
    const struct pr_merged *merged;
    struct buf *err;
};

static void pr_terror(struct pr_decoder *d, const struct pr_yaml_node *n, str tag, enum pr_target out) {
    str t = n->tag.len == 0 ? tag : buf_str(&n->tag);
    struct buf line;
    buf_init(&line, alloc_heap());
    buf_format(&line, "line %lld: cannot unmarshal ", (long long)n->line);
    pr_short_tag(t, &line);
    str value = buf_str(&n->value);
    if (!str_eq(t, STR(PR_SEQ_TAG)) && !str_eq(t, STR(PR_MAP_TAG))) {
        if (value.len > 10) {
            buf_format(&line, " `%.*s...`", 7, value.ptr);
        } else {
            buf_format(&line, " `%.*s`", (int)value.len, value.ptr);
        }
    } else {
        buf_put(&line, value);
    }
    buf_format(&line, " into %s", pr_target_go(out));
    struct buf *b = DECL_PUSH(d->terrors, alloc_heap());
    *b = line;
}

static const struct pr_yaml_node *pr_resolve_alias(const struct pr_workflow *w, const struct pr_yaml_node *n) {
    while (n->kind == pr_yaml_alias && n->alias != PR_YAML_NONE) {
        n = pr_workflow_node(w, n->alias);
    }
    return n;
}

static bool pr_is_merge(const struct pr_yaml_node *n) {
    str tag = buf_str(&n->tag);
    return n->kind == pr_yaml_scalar && str_eq(buf_str(&n->value), STR("<<")) &&
           (pr_no_tag(tag) || pr_short_tag_is(tag, STR(PR_MERGE_TAG)));
}

// Decodes node id into out: *good whether it set it; false on an error that ends the decode.
static bool pr_unmarshal(struct pr_decoder *d, size_t id, struct pr_out_value out, bool *good);

static void pr_job_drop(struct pr_workflow_job *j) {
    buf_drop(&j->key);
    buf_drop(&j->name);
    buf_drop(&j->uses);
}

static void pr_job_init(struct pr_workflow_job *j) {
    buf_init(&j->key, alloc_heap());
    buf_init(&j->name, alloc_heap());
    buf_init(&j->uses, alloc_heap());
    j->if_node = PR_YAML_NONE;
    j->needs = PR_YAML_NONE;
}

static bool pr_scalar(struct pr_decoder *d, const struct pr_yaml_node *n, struct pr_out_value out, bool *good) {
    *good = false;
    struct buf tag;
    buf_init(&tag, alloc_heap());
    bool null = false;
    struct buf binary;
    buf_init(&binary, alloc_heap());
    bool is_binary = false;
    bool ok = true;
    if (pr_indicated_string(n)) {
        buf_put(&tag, STR(PR_STR_TAG));
    } else {
        null = pr_resolve(buf_str(&n->tag), buf_str(&n->value), &tag);
        struct buf want;
        buf_init(&want, alloc_heap());
        pr_short_tag(buf_str(&n->tag), &want);
        str w = buf_str(&want);
        str t = buf_str(&tag);
        // go-yaml refuses a value its explicit tag can't hold (`!!int abc`).
        if (pr_resolvable(w) && w.len > 0 && !str_eq(w, t) && !str_eq(w, STR(PR_STR_TAG)) &&
            !str_eq(w, STR(PR_BINARY_TAG)) && !(str_eq(w, STR(PR_FLOAT_TAG)) && str_eq(t, STR(PR_INT_TAG)))) {
            buf_put(d->err, STR("yaml: cannot decode "));
            pr_short_tag(t, d->err);
            buf_format(d->err, " `%.*s` as a %.*s", (int)n->value.len, n->value.ptr, (int)w.len, w.ptr);
            ok = false;
        } else if (str_eq(t, STR(PR_BINARY_TAG))) {
            is_binary = true;
            if (!base64_decode_lines(&binary, base64_standard, buf_str(&n->value))) {
                buf_put(d->err, STR("yaml: !!binary value contains invalid base64 data"));
                ok = false;
            }
        }
        buf_drop(&want);
    }
    if (ok && null) {
        // d.null: a map is set to nil; a string or a struct is left as it is.
        if (out.target == pr_target_jobs) {
            for (size_t i = 0; i < out.doc->job_count; i++) {
                pr_job_drop(&out.doc->jobs[i]);
            }
            out.doc->job_count = 0;
            out.doc->has_jobs = false;
            *good = true;
        }
    } else if (ok && out.target == pr_target_str) {
        buf_clear(out.s);
        buf_put(out.s, is_binary ? buf_str(&binary) : buf_str(&n->value));
        *good = true;
    } else if (ok) {
        pr_terror(d, n, buf_str(&tag), out.target);
    }
    buf_drop(&binary);
    buf_drop(&tag);
    return ok;
}

static bool pr_merge(struct pr_decoder *d, const struct pr_yaml_node *parent, size_t merge, struct pr_out_value out);

// The jobs map's entry for key, or nullptr.
static struct pr_workflow_job *pr_job_of(struct pr_workflow *w, str key) {
    for (size_t i = 0; i < w->job_count; i++) {
        if (str_eq(buf_str(&w->jobs[i].key), key)) {
            return &w->jobs[i];
        }
    }
    return nullptr;
}

static bool pr_jobs_map(struct pr_decoder *d, size_t id, struct pr_out_value out) {
    struct pr_workflow *w = d->w;
    const struct pr_merged *merged = d->merged;
    d->merged = nullptr;
    size_t merge_node = PR_YAML_NONE;
    bool map_is_new = !out.doc->has_jobs;
    out.doc->has_jobs = true;
    size_t l = pr_workflow_node(w, id)->content_len;
    struct buf k;
    buf_init(&k, alloc_heap());
    bool ok = true;
    for (size_t i = 0; i + 1 < l && ok; i += 2) {
        size_t kn = w->nodes[id].content[i];
        size_t vn = w->nodes[id].content[i + 1];
        if (pr_is_merge(&w->nodes[kn])) {
            merge_node = vn;
            continue;
        }
        buf_clear(&k);
        bool good = false;
        ok = pr_unmarshal(d, kn, (struct pr_out_value){.target = pr_target_str, .s = &k}, &good);
        if (!ok || !good || (merged != nullptr && pr_merged_has_str(merged, buf_str(&k)))) {
            continue;
        }
        struct pr_workflow_job e;
        pr_job_init(&e);
        bool present = pr_job_of(out.doc, buf_str(&k)) != nullptr;
        ok = pr_unmarshal(d, vn, (struct pr_out_value){.target = pr_target_job, .doc = out.doc, .job = &e}, &good);
        if (ok && (good || (pr_node_tag_is(w, &w->nodes[vn], STR(PR_NULL_TAG)) && (map_is_new || !present)))) {
            pr_buf_set(&e.key, buf_str(&k));
            struct pr_workflow_job *slot = pr_job_of(out.doc, buf_str(&k));
            if (slot == nullptr) {
                if (out.doc->jobs == nullptr || out.doc->job_count == out.doc->job_cap) {
                    size_t cap = out.doc->job_cap == 0 ? 8 : out.doc->job_cap * 2;
                    out.doc->jobs = out.doc->jobs == nullptr
                                        ? ALLOC(alloc_heap(), struct pr_workflow_job, cap)
                                        : ALLOC_RESIZE(alloc_heap(), out.doc->jobs, out.doc->job_cap, cap);
                    out.doc->job_cap = cap;
                }
                slot = &out.doc->jobs[out.doc->job_count++];
            } else {
                pr_job_drop(slot);
            }
            *slot = e;
        } else {
            pr_job_drop(&e);
        }
    }
    buf_drop(&k);
    if (ok && merge_node != PR_YAML_NONE) {
        d->merged = merged;
        ok = pr_merge(d, &w->nodes[id], merge_node, out);
    }
    d->merged = merged;
    return ok;
}

// The field of a struct target name is, or "".
static str pr_field(enum pr_target t, str name) {
    if (t == pr_target_doc) {
        return str_eq(name, STR("jobs")) ? STR("jobs") : STR("");
    }
    static const char *const fields[] = {"name", "if", "needs", "uses"};
    for (size_t i = 0; i < 4; i++) {
        if (str_eq(name, str_from(fields[i]))) {
            return str_from(fields[i]);
        }
    }
    return STR("");
}

static bool pr_mapping_struct(struct pr_decoder *d, size_t id, struct pr_out_value out) {
    struct pr_workflow *w = d->w;
    const struct pr_merged *merged = d->merged;
    d->merged = nullptr;
    size_t merge_node = PR_YAML_NONE;
    str done[4] = {0};
    size_t done_count = 0;
    size_t l = w->nodes[id].content_len;
    struct buf name;
    buf_init(&name, alloc_heap());
    bool ok = true;
    for (size_t i = 0; i + 1 < l && ok; i += 2) {
        size_t kn = w->nodes[id].content[i];
        size_t vn = w->nodes[id].content[i + 1];
        if (pr_is_merge(&w->nodes[kn])) {
            merge_node = vn;
            continue;
        }
        buf_clear(&name);
        bool good = false;
        ok = pr_unmarshal(d, kn, (struct pr_out_value){.target = pr_target_str, .s = &name}, &good);
        if (!ok || !good || (merged != nullptr && pr_merged_has_str(merged, buf_str(&name)))) {
            continue;
        }
        str field = pr_field(out.target, buf_str(&name));
        if (field.len == 0) {
            continue;
        }
        bool again = false;
        for (size_t k = 0; k < done_count && !again; k++) {
            again = str_eq(done[k], field);
        }
        if (again) {
            struct buf *b = DECL_PUSH(d->terrors, alloc_heap());
            buf_init(b, alloc_heap());
            buf_format(b, "line %lld: field %.*s already set in type %s", (long long)w->nodes[kn].line,
                       (int)name.len, name.ptr, pr_target_go(out.target));
            continue;
        }
        done[done_count++] = field;
        if (out.target == pr_target_doc) {
            ok = pr_unmarshal(d, vn, (struct pr_out_value){.target = pr_target_jobs, .doc = out.doc}, &good);
        } else if (str_eq(field, STR("name"))) {
            ok = pr_unmarshal(d, vn, (struct pr_out_value){.target = pr_target_str, .s = &out.job->name}, &good);
        } else if (str_eq(field, STR("uses"))) {
            ok = pr_unmarshal(d, vn, (struct pr_out_value){.target = pr_target_str, .s = &out.job->uses}, &good);
        } else if (str_eq(field, STR("if"))) {
            // A yaml.Node field takes the node as it is, an alias's included.
            out.job->if_node = vn;
        } else {
            out.job->needs = vn;
        }
    }
    buf_drop(&name);
    d->merged = merged;
    if (ok && merge_node != PR_YAML_NONE) {
        ok = pr_merge(d, &w->nodes[id], merge_node, out);
    }
    return ok;
}

static bool pr_mapping(struct pr_decoder *d, size_t id, struct pr_out_value out, bool *good) {
    struct pr_workflow *w = d->w;
    const struct pr_yaml_node *n = &w->nodes[id];
    size_t l = n->content_len;
    size_t before = d->terrors.len;
    for (size_t i = 0; i + 1 < l; i += 2) {
        const struct pr_yaml_node *ni = &w->nodes[n->content[i]];
        for (size_t j = i + 2; j + 1 < l; j += 2) {
            const struct pr_yaml_node *nj = &w->nodes[n->content[j]];
            if (ni->kind == nj->kind && str_eq(buf_str(&ni->value), buf_str(&nj->value))) {
                struct buf *b = DECL_PUSH(d->terrors, alloc_heap());
                buf_init(b, alloc_heap());
                buf_format(b, "line %lld: mapping key ", (long long)nj->line);
                pr_quote(buf_str(&nj->value), b);
                buf_format(b, " already defined at line %lld", (long long)ni->line);
            }
        }
    }
    *good = false;
    if (d->terrors.len > before) {
        return true;
    }
    switch (out.target) {
    case pr_target_doc:
    case pr_target_job:
        *good = true;
        return pr_mapping_struct(d, id, out);
    case pr_target_str:
        pr_terror(d, n, STR(PR_MAP_TAG), pr_target_str);
        return true;
    case pr_target_jobs:
        *good = true;
        return pr_jobs_map(d, id, out);
    }
    return true;
}

static bool pr_unmarshal(struct pr_decoder *d, size_t id, struct pr_out_value out, bool *good) {
    struct pr_workflow *w = d->w;
    const struct pr_yaml_node *n = pr_workflow_node(w, id);
    *good = false;
    switch (n->kind) {
    case pr_yaml_document:
        if (n->content_len == 1) {
            if (!pr_unmarshal(d, n->content[0], out, good)) {
                return false;
            }
            *good = true;
        }
        return true;
    case pr_yaml_alias: {
        for (size_t i = 0; i < d->alias_count; i++) {
            if (d->aliases[i] == id) {
                buf_format(d->err, "yaml: anchor '%.*s' value contains itself", (int)n->value.len, n->value.ptr);
                return false;
            }
        }
        if (d->alias_count == d->alias_cap) {
            size_t cap = d->alias_cap == 0 ? 8 : d->alias_cap * 2;
            d->aliases = d->aliases == nullptr ? ALLOC(alloc_heap(), size_t, cap)
                                               : ALLOC_RESIZE(alloc_heap(), d->aliases, d->alias_cap, cap);
            d->alias_cap = cap;
        }
        d->aliases[d->alias_count++] = id;
        bool ok = pr_unmarshal(d, n->alias, out, good);
        d->alias_count--;
        return ok;
    }
    case pr_yaml_scalar:
        return pr_scalar(d, n, out, good);
    case pr_yaml_mapping:
        return pr_mapping(d, id, out, good);
    case pr_yaml_sequence:
        pr_terror(d, n, STR(PR_SEQ_TAG), out.target);
        return true;
    case pr_yaml_zero:
        break;
    }
    buf_put(d->err, STR("yaml: cannot decode node with unknown kind 0"));
    return false;
}

static bool pr_merge(struct pr_decoder *d, const struct pr_yaml_node *parent, size_t merge, struct pr_out_value out) {
    struct pr_workflow *w = d->w;
    const struct pr_merged *saved = d->merged;
    struct pr_merged keys = {0};
    if (d->merged == nullptr) {
        struct buf k;
        buf_init(&k, alloc_heap());
        for (size_t i = 0; i < parent->content_len; i += 2) {
            const struct pr_yaml_node *kn = pr_resolve_alias(w, &w->nodes[parent->content[i]]);
            buf_clear(&k);
            pr_node_tag(w, kn, &k);
            if (str_eq(buf_str(&k), STR(PR_NULL_TAG))) {
                continue;
            }
            buf_put_byte(&k, ':');
            buf_put(&k, buf_str(&kn->value));
            if (!pr_merged_has(&keys, buf_str(&k))) {
                struct buf *b = DECL_PUSH(keys.keys, alloc_heap());
                *b = pr_buf_of(buf_str(&k));
            }
        }
        buf_drop(&k);
        d->merged = &keys;
    }
    const struct pr_yaml_node *m = &w->nodes[merge];
    bool ok = true;
    size_t *outs = ALLOC(alloc_heap(), size_t, m->content_len + 1);
    size_t count = 0;
    switch (m->kind) {
    case pr_yaml_mapping:
        outs[count++] = merge;
        break;
    case pr_yaml_alias:
        ok = m->alias == PR_YAML_NONE || w->nodes[m->alias].kind == pr_yaml_mapping;
        outs[count++] = merge;
        break;
    case pr_yaml_sequence:
        for (size_t i = 0; i < m->content_len && ok; i++) {
            const struct pr_yaml_node *ni = &w->nodes[m->content[i]];
            if (ni->kind == pr_yaml_alias) {
                ok = ni->alias == PR_YAML_NONE || w->nodes[ni->alias].kind == pr_yaml_mapping;
            } else {
                ok = ni->kind == pr_yaml_mapping;
            }
            outs[count++] = m->content[i];
        }
        break;
    case pr_yaml_zero:
    case pr_yaml_document:
    case pr_yaml_scalar:
        ok = false;
        break;
    }
    if (!ok) {
        buf_put(d->err, STR(PR_WANT_MAP));
    }
    for (size_t i = 0; i < count && ok; i++) {
        bool good = false;
        ok = pr_unmarshal(d, outs[i], out, &good);
    }
    ALLOC_DROP(alloc_heap(), outs, m->content_len + 1);
    forgejo_list_drop(&decl_string, &keys.keys);
    d->merged = saved;
    return ok;
}

// --- The workflow -------------------------------------------------------------------------------------

void pr_workflow_drop(struct pr_workflow *w) {
    for (size_t i = 0; i < w->node_count; i++) {
        struct pr_yaml_node *n = &w->nodes[i];
        buf_drop(&n->tag);
        buf_drop(&n->value);
        if (n->content != nullptr) {
            ALLOC_DROP(alloc_heap(), n->content, n->content_cap);
        }
    }
    if (w->nodes != nullptr) {
        ALLOC_DROP(alloc_heap(), w->nodes, w->node_cap);
    }
    for (size_t i = 0; i < w->job_count; i++) {
        pr_job_drop(&w->jobs[i]);
    }
    if (w->jobs != nullptr) {
        ALLOC_DROP(alloc_heap(), w->jobs, w->job_cap);
    }
    *w = (struct pr_workflow){0};
}

const struct pr_workflow_job *pr_workflow_job(const struct pr_workflow *w, str key) {
    for (size_t i = 0; i < w->job_count; i++) {
        if (str_eq(buf_str(&w->jobs[i].key), key)) {
            return &w->jobs[i];
        }
    }
    return nullptr;
}

bool pr_workflow_read(str data, struct pr_workflow *doc, struct buf *err) {
    *doc = (struct pr_workflow){0};
    struct pr_yaml_parser p = {.doc = doc, .err = err};
    buf_init(&p.input, alloc_heap());
    buf_put(&p.input, data.len == 0 ? STR("\n") : data);
    if (yaml_parser_initialize(&p.parser) == 0) {
        fault("pr: libyaml has no memory for a parser");
    }
    yaml_parser_set_input_string(&p.parser, (const unsigned char *)p.input.ptr, p.input.len);
    size_t root = PR_YAML_NONE;
    bool ok = pr_yaml_expect(&p, YAML_STREAM_START_EVENT) && pr_yaml_parse(&p, &root);
    if (p.has_event) {
        yaml_event_delete(&p.event);
    }
    yaml_parser_delete(&p.parser);
    buf_drop(&p.input);
    forgejo_list_drop(&decl_string, &p.anchor_names);
    if (p.anchor_ids != nullptr) {
        ALLOC_DROP(alloc_heap(), p.anchor_ids, p.anchor_cap);
    }
    if (!ok || root == PR_YAML_NONE) {
        return ok;
    }
    struct pr_decoder d = {.w = doc, .err = err};
    bool good = false;
    ok = pr_unmarshal(&d, root, (struct pr_out_value){.target = pr_target_doc, .doc = doc}, &good);
    if (ok && d.terrors.len > 0) {
        buf_put(err, STR("yaml: unmarshal errors:\n  "));
        for (size_t i = 0; i < d.terrors.len; i++) {
            if (i > 0) {
                buf_put(err, STR("\n  "));
            }
            buf_put(err, buf_str(&d.terrors.items[i]));
        }
        ok = false;
    }
    forgejo_list_drop(&decl_string, &d.terrors);
    if (d.aliases != nullptr) {
        ALLOC_DROP(alloc_heap(), d.aliases, d.alias_cap);
    }
    return ok;
}
