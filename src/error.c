// pr's errors (error.rs): a text worded as the Go's, and what kind of failure it is, as the Go told
// them apart with errors.Is. A wrapped error keeps its kind.
#include "internal.h"

str pr_error_text(const struct pr_error *e) {
    return error_text(&e->text);
}

bool pr_error_is_forgejo(const struct pr_error *e, enum forgejo_kind k) {
    return e->kind == pr_forgejo && e->forgejo == k;
}

void pr_fail(struct pr_error *err, enum pr_kind kind, const char *format, ...) {
    va_list args;
    va_start(args, format);
    struct buf b;
    buf_init(&b, alloc_heap());
    buf_vformat(&b, format, args);
    va_end(args);
    pr_fail_text(err, buf_str(&b));
    err->kind = kind;
    buf_drop(&b);
}

void pr_fail_text(struct pr_error *err, str text) {
    error_set(&err->text, "%.*s", (int)text.len, text.ptr);
    err->kind = pr_other;
    err->forgejo = forgejo_other;
}

void pr_fail_forgejo(struct pr_error *err, const struct forgejo_error *f) {
    pr_fail_text(err, forgejo_error_text(f));
    if (f->kind != forgejo_other) {
        err->kind = pr_forgejo;
        err->forgejo = f->kind;
    }
}

// err's text with before and after around it, its kind kept.
static void pr_error_around(struct pr_error *err, str before, str after) {
    struct buf b;
    buf_init(&b, alloc_heap());
    buf_put(&b, before);
    buf_put(&b, error_text(&err->text));
    buf_put(&b, after);
    error_set(&err->text, "%.*s", (int)b.len, b.ptr);
    buf_drop(&b);
}

void pr_wrap(struct pr_error *err, const char *format, ...) {
    va_list args;
    va_start(args, format);
    struct buf b;
    buf_init(&b, alloc_heap());
    buf_vformat(&b, format, args);
    va_end(args);
    pr_error_around(err, buf_str(&b), STR(""));
    buf_drop(&b);
}

void pr_then(struct pr_error *err, const char *format, ...) {
    va_list args;
    va_start(args, format);
    struct buf b;
    buf_init(&b, alloc_heap());
    buf_vformat(&b, format, args);
    va_end(args);
    pr_error_around(err, STR(""), buf_str(&b));
    buf_drop(&b);
}

void pr_fail_timed_out(struct pr_error *err) {
    pr_fail(err, pr_timed_out, "timed out");
}

void pr_fail_closed(struct pr_error *err) {
    pr_fail(err, pr_closed, "closed without merge");
}

void pr_fail_not_green(struct pr_error *err) {
    pr_fail(err, pr_not_green, "CI did not pass");
}

void pr_fail_no_ci(struct pr_error *err) {
    pr_fail(err, pr_no_ci, "no CI reported");
}

enum status pr_client(struct forgejo_client **c, struct pr_error *err) {
    struct forgejo_error ferr;
    if (forgejo_client_new(c, &ferr) != status_ok) {
        pr_fail_forgejo(err, &ferr);
        return status_failed;
    }
    return status_ok;
}

// --- Where output goes ------------------------------------------------------------------------------

static void pr_out_to_stdout(void *, str bytes) {
    struct error ignored;
    (void)platform_stdout_write(bytes, &ignored);
}

static void pr_out_to_stderr(void *, str bytes) {
    struct error ignored;
    (void)platform_stderr_write(bytes, &ignored);
}

static void pr_out_to_buf(void *context, str bytes) {
    buf_put(context, bytes);
}

struct pr_out pr_out_stdout(void) {
    return (struct pr_out){.write = pr_out_to_stdout};
}

struct pr_out pr_out_stderr(void) {
    return (struct pr_out){.write = pr_out_to_stderr};
}

struct pr_out pr_out_buf(struct buf *b) {
    return (struct pr_out){.write = pr_out_to_buf, .context = b};
}

void pr_say(struct pr_out o, const char *format, ...) {
    va_list args;
    va_start(args, format);
    struct buf b;
    buf_init(&b, alloc_heap());
    buf_vformat(&b, format, args);
    va_end(args);
    o.write(o.context, buf_str(&b));
    buf_drop(&b);
}
