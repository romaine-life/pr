// The world the caller runs in (world.go): its pane, and the tab option the hold sets.
#include "internal.h"

#include <stdatomic.h>

#include <language.h>
#include <sessions/calls.h>
#include <sessions/door.h>

enum status pr_world_connect(struct lang_mine *mine) {
    // pr is an app of ix: it asks the ix it runs in, through its run's line, and its pane is its World's caller.
    // Nothing outside ix calls in (kb ix-is-functions-commands-only-in-the-shell).
    struct lang_world *app = lang_world_current();
    *mine = (struct lang_mine){0};
    if (app == nullptr || sessions_core_line_current() == nullptr) {
        return status_failed;
    }
    mine->world = app;
    const struct lang_app_caller *caller = lang_world_app_caller(app);
    if (caller != nullptr && caller->has_pane) {
        mine->has_pane = true;
        mine->pane = caller->pane;
    }
    return status_ok;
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
    if (!mine->has_pane) {
        return; // a pr in no pane has no tab
    }
    struct lang_pane_id id = {.id = mine->pane};
    struct lang_target target = {.target.pane = &id, .target_case = lang_target_is_pane};
    struct sessions_call_option_at at = {.scope = lang_option_scope_tab, .target = &target};
    struct sessions_call_error werr;
    (void)sessions_call_option_set(sessions_core_line_current(), &at, name, &label, &werr);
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
