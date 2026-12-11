// The hold a waiting tool takes on its session's window (hold.go, ATC-62): strip-owner keeps the
// window from waking while the tool waits, and the tab shows what it waits for. Ctrl-C lets the
// hold go before the tool ends with 130.
#include "internal.h"

#include <stdatomic.h>
#include <stdlib.h>

#include <language.h>

// The hold the interrupt lets go, while one is held.
static _Atomic(struct sproto_release *) pr_held;

static void pr_on_interrupt(void *, int32_t) {
    struct sproto_release *h = atomic_exchange(&pr_held, nullptr);
    if (h != nullptr) {
        sproto_release_call(h);
    }
    exit(130);
}

void pr_hold(str label, struct pr_release *out) {
    *out = (struct pr_release){0};
    struct buf session;
    buf_init(&session, alloc_heap());
    pr_current_session(&session);
    struct lang_mine mine;
    if (session.len == 0 || pr_world_connect(&mine) != status_ok) {
        buf_drop(&session);
        return;
    }
    struct buf pane;
    buf_init(&pane, alloc_heap());
    pr_world_pane(&mine, &pane);
    struct error err;
    if (pane.len == 0 || sproto_hold(buf_str(&session), label, &out->release, &err) != status_ok) {
        buf_drop(&pane);
        pr_world_let_go(&mine);
        buf_drop(&session);
        return;
    }
    pr_world_set_tab_option(&mine, STR(PR_HOLD_OPTION), label);
    buf_drop(&pane);
    pr_world_let_go(&mine);
    buf_drop(&session);
    out->held = true;
    atomic_store(&pr_held, &out->release);
    const int32_t sigs[] = {PLATFORM_SIGINT};
    platform_signal_start_callback(pr_on_interrupt, nullptr, sigs, 1);
}

void pr_release(struct pr_release *r) {
    if (!r->held) {
        return;
    }
    r->held = false;
    platform_signal_stop();
    struct sproto_release *h = atomic_exchange(&pr_held, nullptr);
    if (h != nullptr) {
        sproto_release_call(h);
    }
}

void pr_show_hold(str label) {
    struct buf session;
    buf_init(&session, alloc_heap());
    pr_current_session(&session);
    struct lang_mine mine;
    if (session.len > 0 && pr_world_connect(&mine) == status_ok) {
        pr_world_set_tab_option(&mine, STR(PR_HOLD_OPTION), label);
        pr_world_let_go(&mine);
    }
    buf_drop(&session);
}
