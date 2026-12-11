// The world the caller runs in (world.go): its pane, and the tab option the hold sets.
#include "internal.h"

#include <stdatomic.h>

#include <language.h>

// The caller's pane as the world knows it, into mine: a Query of the caller's pane_id, as
// connect_caller asks it.
static void pr_app_pane(struct lang_world *w, struct lang_mine *mine) {
    struct lang_caller caller = {0};
    struct lang_target target = {0};
    lang_target_set_caller(&target, &caller);
    struct lang_field_ref field = {0};
    lang_field_ref_set_known(&field, lang_field_pane_id);
    struct lang_query query = {.target = &target, .fields = {&field, 1}};
    struct lang_record *record = nullptr;
    struct lang_world_error werr;
    if (lang_world_query(w, &query, &record, &werr) != status_ok) {
        return; // a pr in no pane
    }
    for (size_t i = 0; i < record->values.len && !mine->has_pane; i++) {
        const struct lang_value *v = record->values.items[i].value;
        const struct lang_pane_id *pane = v != nullptr ? lang_value_get_pane(v) : nullptr;
        if (pane != nullptr) {
            mine->has_pane = true;
            mine->pane = pane->id;
        }
    }
    lang_free(alloc_heap(), &lang_record_desc, record);
}

enum status pr_world_connect(struct lang_mine *mine) {
    struct lang_world *app = lang_world_current();
    if (app != nullptr) {
        // In the world's own process pr is no world's caller: the World it was handed on its run
        // thread, which entry made and frees (ORD-1004).
        *mine = (struct lang_mine){.world = app};
        pr_app_pane(app, mine);
        return status_ok;
    }
    struct platform_caller_facts f;
    platform_caller_facts(alloc_heap(), &f);
    struct lang_caller_facts facts = {
        .tty = buf_str(&f.tty),
        .working_directory = buf_str(&f.working_directory),
        .parent_pids = {f.parent_pids.items, f.parent_pids.len},
        .pid = f.pid,
    };
    *mine = (struct lang_mine){0};
    struct lang_world_error werr;
    enum status s = lang_world_connect_caller(alloc_heap(), buf_str(&f.ix), &facts, mine, &werr);
    platform_caller_facts_drop(&f);
    return s;
}

void pr_world_let_go(struct lang_mine *mine) {
    if (mine->world == lang_world_current()) {
        mine->world = nullptr;
    }
    lang_mine_drop(mine);
}

void pr_world_pane(const struct lang_mine *mine, struct buf *out) {
    if (mine->has_pane) {
        buf_format(out, "%%%u", (unsigned)mine->pane);
    }
}

void pr_world_set_tab_option(struct lang_mine *mine, str name, str label) {
    struct allocator *a = alloc_heap();
    struct lang_option_set set = {.scope = lang_option_scope_tab,
                                  .target = lang_new(a, &lang_target_desc),
                                  .name = lang_str_copy(a, name),
                                  .value = lang_new(a, &lang_value_desc)};
    lang_target_set_caller(set.target, lang_new(a, &lang_caller_desc));
    lang_value_set_text(set.value, lang_str_copy(a, label));
    struct lang_world_error werr;
    (void)lang_world_option_set(mine->world, &set, &werr);
    lang_clear(a, &lang_option_set_desc, &set);
}

// The caller's pane, read once ("" outside a world).
static struct buf pr_pane;
static atomic_int pr_pane_state; // 0 not yet, 1 reading, 2 read

static void pr_caller_pane(struct buf *out) {
    if (lang_world_current() != nullptr) {
        // In the world's own process each pr runs in a pane of its own: read it every time.
        struct lang_mine mine;
        if (pr_world_connect(&mine) == status_ok) {
            pr_world_pane(&mine, out);
            pr_world_let_go(&mine);
        }
        return;
    }
    int expected = 0;
    if (atomic_compare_exchange_strong(&pr_pane_state, &expected, 1)) {
        buf_init(&pr_pane, alloc_process());
        struct lang_mine mine;
        if (pr_world_connect(&mine) == status_ok) {
            pr_world_pane(&mine, &pr_pane);
            pr_world_let_go(&mine);
        }
        atomic_store(&pr_pane_state, 2);
    }
    while (atomic_load(&pr_pane_state) != 2) {
    }
    buf_put(out, buf_str(&pr_pane));
}

void pr_session_pane(str session, struct buf *out) {
    if (session.len > 0) {
        pr_caller_pane(out);
    }
}
