// What every pr tool's command line shares (cli.go). The tools run inside ix.exe, so where the Go
// exited these say the code to end with.
#include "internal.h"

bool pr_args_of(str tool, str rest, const str *args, size_t count, struct pr_ref *r, size_t *used) {
    struct pr_error err;
    if (pr_parse_ref(args, count, r, used, &err) != status_ok) {
        pr_say(pr_out_stderr(), "usage: %.*s <owner/repo> <number> | <PR URL> %.*s\n", (int)tool.len, tool.ptr,
               (int)rest.len, rest.ptr);
        return false;
    }
    return true;
}

int pr_exit_code(str tool, const struct pr_error *err) {
    if (err == nullptr) {
        return 0;
    }
    str text = pr_error_text(err);
    pr_say(pr_out_stderr(), "%.*s: %.*s\n", (int)tool.len, tool.ptr, (int)text.len, text.ptr);
    return 1;
}
