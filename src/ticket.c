// The work package a PR's description links (ticket.go): every PR links its OpenProject work
// package by its project-based ID, and anvil's hand-over checks it is one.
#include "internal.h"

#include <authclient.h>
#include <netclient.h>
#include <work_items_app.h>

#include "pr_doors.h"

#define PR_NO_TICKET                                                                                               \
    "a PR's description must link its OpenProject work package by its project-based ID (" AUTHCLIENT_OPENPROJECT_URL \
    "/wp/HOMECFG-53); file one first if there is none"
#define PR_NO_ITEM                                                                                                 \
    "a PR's description must link its work item by its ID (" WI_LINK "HOMECFG-53); file one first if there is none"

// What OpenProject says of a work package: the ID it answers to.
#define PR_TICKET_FOUND(X) X(string, display_id, "displayId", .flags = DECL_DEFAULT)
DECL_RECORD(pr_ticket_found, PR_TICKET_FOUND);
DECL_DESCRIBE(pr_ticket_found, PR_TICKET_FOUND, .null_empty = true);

// Why wp isn't a work package OpenProject has, appended to why; nothing when it is.
static void pr_look_up_ticket(str wp, struct buf *why) {
    int w = (int)wp.len;
    struct authclient_credentials cred;
    struct authclient_error aerr;
    if (authclient_read_openproject_credentials(nullptr, &cred, &aerr) != status_ok) {
        str e = authclient_error_text(&aerr);
        buf_format(why, "can't check %.*s: %.*s", w, wp.ptr, (int)e.len, e.ptr);
        return;
    }
    struct buf url;
    buf_init(&url, alloc_heap());
    buf_format(&url, AUTHCLIENT_OPENPROJECT_URL "/api/v3/work_packages/%.*s", w, wp.ptr);
    struct buf bearer;
    buf_init(&bearer, alloc_heap());
    buf_format(&bearer, "Bearer %.*s", (int)cred.token.len, cred.token.ptr);
    struct netclient_header header = {STR("Authorization"), buf_str(&bearer)};
    struct netclient_request req = {
        .method = STR("GET"), .url = buf_str(&url), .headers = &header, .header_count = 1};
    struct netclient_response *resp = nullptr;
    struct netclient_error nerr;
    enum status sent = pr_door_openproject(nullptr, netclient_shared(), &req, &resp, &nerr);
    buf_drop(&bearer);
    buf_drop(&url);
    authclient_credentials_drop(&cred);
    if (sent != status_ok) {
        str e = netclient_error_text(&nerr);
        buf_format(why, "can't check %.*s: OpenProject didn't answer (%.*s)", w, wp.ptr, (int)e.len, e.ptr);
        return;
    }
    uint16_t code = netclient_response_status(resp);
    if (code == 404) {
        buf_format(why, "%.*s isn't a work package in OpenProject; file one first", w, wp.ptr);
    } else if (code >= 400) {
        buf_format(why, "can't check %.*s: OpenProject answered %u", w, wp.ptr, (unsigned)code);
    } else {
        struct buf body;
        buf_init(&body, alloc_heap());
        struct pr_ticket_found found = {0};
        struct error derr;
        if (netclient_response_read_all(resp, &body, &nerr) != status_ok) {
            str e = netclient_error_text(&nerr);
            buf_format(why, "can't check %.*s: OpenProject didn't answer (%.*s)", w, wp.ptr, (int)e.len, e.ptr);
        } else if (decl_json_read(&pr_ticket_found_decl, buf_str(&body), &found, alloc_heap(), &derr) != status_ok) {
            str e = error_text(&derr);
            buf_format(why, "can't check %.*s: OpenProject didn't answer (%.*s)", w, wp.ptr, (int)e.len, e.ptr);
        } else if (!str_eq(buf_str(&found.display_id), wp)) {
            buf_format(why, "%.*s isn't a work package in OpenProject (it resolved to %.*s)", w, wp.ptr,
                       (int)found.display_id.len, found.display_id.ptr);
        }
        decl_drop(&pr_ticket_found_decl, &found);
        buf_drop(&body);
    }
    netclient_response_free(resp);
}

// The same of ix's own work items (ix/work-items), read on this PC.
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

// What a test answers a look-up with, in place of OpenProject.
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
    if (wi_used()) {
        for (size_t i = 0; i < text.len; i++) {
            str item;
            if (wi_link_at(text, i, &item) > 0) {
                pr_ticket_add(out, item);
            }
        }
        return;
    }
    size_t from = 0;
    size_t start = 0;
    size_t end = 0;
    str id;
    while (from < text.len && pr_match(pr_pattern_ticket, text, from, &start, &end, &id)) {
        pr_ticket_add(out, id);
        from = end;
    }
}

void pr_ticket_problem(str body, struct buf *out) {
    struct forgejo_strings ids = {0};
    pr_ticket_ids(body, &ids);
    if (ids.len == 0) {
        buf_put(out, wi_used() ? STR(PR_NO_ITEM) : STR(PR_NO_TICKET));
    }
    for (size_t i = 0; i < ids.len; i++) {
        size_t before = out->len;
        if (pr_look_up != nullptr) {
            pr_look_up(buf_str(&ids.items[i]), out);
        } else if (wi_used()) {
            pr_look_up_item(buf_str(&ids.items[i]), out);
        } else {
            pr_look_up_ticket(buf_str(&ids.items[i]), out);
        }
        if (out->len > before) {
            break;
        }
    }
    forgejo_list_drop(&decl_string, &ids);
}
