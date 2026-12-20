// The work item a PR's description links (ticket.go): every PR links its work item by its ID, and anvil's hand-over
// checks it is one. They are ix/work-items' records, read on this PC (OpenProject's door went: SES-1020).
#include "internal.h"

#include <work_items_app.h>

#define PR_NO_ITEM                                                                                                 \
    "a PR's description must link its work item by its ID (" WI_LINK "HOMECFG-53); file one first if there is none"

// Why wp isn't a work item this PC has, appended to why; nothing when it is.
static void pr_look_up_item(str wp, struct buf *why) {
    struct wi_item i;
    bool missing = false;
    struct error err;
    if (wi_read(wp, alloc_heap(), &i, &missing, &err) != status_ok) {
        if (missing) {
            buf_format(why, "there is no work item %.*s; file one first", (int)wp.len, wp.ptr);
        } else {
            buf_format(why, "can't check %.*s: %s", (int)wp.len, wp.ptr, err.text);
        }
    }
    wi_item_drop(&i);
}

// What a test answers a look-up with, in place of this PC's work items.
static pr_ticket_look_up_fn *pr_look_up;

void pr_set_ticket_look_up(pr_ticket_look_up_fn *f) {
    pr_look_up = f;
}

static void pr_ticket_add(struct forgejo_strings *out, str id) {
    for (size_t i = 0; i < out->len; i++) {
        if (str_eq(buf_str(&out->items[i]), id)) {
            return;
        }
    }
    struct buf *b = DECL_PUSH(*out, alloc_heap());
    *b = pr_buf_of(id);
}

void pr_ticket_ids(str text, struct forgejo_strings *out) {
    for (size_t i = 0; i < text.len; i++) {
        str item;
        if (wi_link_at(text, i, &item) > 0) {
            pr_ticket_add(out, item);
        }
    }
}

void pr_ticket_problem(str body, struct buf *out) {
    struct forgejo_strings ids = {0};
    pr_ticket_ids(body, &ids);
    if (ids.len == 0) {
        buf_put(out, STR(PR_NO_ITEM));
    }
    for (size_t i = 0; i < ids.len; i++) {
        size_t before = out->len;
        if (pr_look_up != nullptr) {
            pr_look_up(buf_str(&ids.items[i]), out);
        } else {
            pr_look_up_item(buf_str(&ids.items[i]), out);
        }
        if (out->len > before) {
            break;
        }
    }
    forgejo_list_drop(&decl_string, &ids);
}
