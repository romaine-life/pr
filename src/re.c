// The few patterns pr reads the Go's way (the Rust's re! and bre!), compiled once with PCRE2 in
// its byte mode, where \b and the classes are ASCII's as Go's are. The other patterns the Rust had
// are read by hand where they are used.
#include "internal.h"

#include <stdatomic.h>

#include <pcre2_world.h>

static const char *const pr_patterns[pr_pattern_count] = {
    [pr_pattern_ticket] = "https://openproject\\.home\\.romaine\\.life/wp/([A-Z][A-Z0-9_]*-[0-9]+)\\b",
    [pr_pattern_scanner] = "(?i)scan|security|codeql|wiz|trivy|semgrep|gitleaks|snyk|dependency-review",
    [pr_pattern_log_stamp] = "^[0-9]{4}-[0-9][0-9]-[0-9][0-9]T[0-9:.]+Z ",
    // PCRE2 reads the escape, so the source holds no ESC byte.
    [pr_pattern_ansi] = "\\x1b\\[[0-9;?]*[A-Za-z]",
    [pr_pattern_error_word] = ("(?i)\\b(errors?|fail(ed|ure)?|fatal|panic|exception|traceback|denied|refused|"
                               "timed? ?out|not found|cannot|can't|unable)\\b"),
    // A condition that decides for itself whether a failed need matters (skipped.go).
    [pr_pattern_status_check] = "\\b(always|success|failure|cancelled)[\\t\\n\\f\\r ]*\\(",
    // How a log's first line names the runner that took the job (runners.go).
    [pr_pattern_runner_line] = "Runner ([0-9a-f-]{36}) ",
};

static pcre2_code *pr_compiled[pr_pattern_count];
static atomic_int pr_compiled_state; // 0 not yet, 1 compiling, 2 ready

static void pr_compile(void) {
    int expected = 0;
    if (atomic_compare_exchange_strong(&pr_compiled_state, &expected, 1)) {
        pcre2_general_context *kept = pcre2_world_context(alloc_process());
        pcre2_compile_context *compiling = pcre2_compile_context_create(kept);
        for (size_t i = 0; i < pr_pattern_count; i++) {
            int code = 0;
            PCRE2_SIZE at = 0;
            pr_compiled[i] = pcre2_compile((PCRE2_SPTR)pr_patterns[i], PCRE2_ZERO_TERMINATED, 0, &code, &at, compiling);
            if (pr_compiled[i] == nullptr) {
                PCRE2_UCHAR message[256];
                pcre2_get_error_message(code, message, sizeof message);
                fault("pr: pattern %zu doesn't compile at %zu: %s", i, (size_t)at, (const char *)message);
            }
        }
        pcre2_compile_context_free(compiling);
        pcre2_general_context_free(kept);
        atomic_store(&pr_compiled_state, 2);
    }
    while (atomic_load(&pr_compiled_state) != 2) {
    }
}

bool pr_match(enum pr_pattern p, str s, size_t at, size_t *start, size_t *end, str *group1) {
    pr_compile();
    pcre2_general_context *memory = pcre2_world_context(alloc_heap());
    pcre2_match_data *match = pcre2_match_data_create_from_pattern(pr_compiled[p], memory);
    int rc = pcre2_match(pr_compiled[p], (PCRE2_SPTR)(s.len == 0 ? "" : s.ptr), s.len, at, 0, match, nullptr);
    bool found = rc > 0;
    if (found) {
        PCRE2_SIZE *v = pcre2_get_ovector_pointer(match);
        if (start != nullptr) {
            *start = v[0];
        }
        if (end != nullptr) {
            *end = v[1];
        }
        if (group1 != nullptr) {
            *group1 = rc > 1 && v[2] != PCRE2_UNSET ? str_slice(s, v[2], v[3] - v[2]) : (str){0};
        }
    }
    pcre2_match_data_free(match);
    pcre2_general_context_free(memory);
    return found;
}

void pr_strip_pattern(enum pr_pattern p, str s, struct buf *out) {
    size_t from = 0;
    size_t start = 0;
    size_t end = 0;
    while (from <= s.len && pr_match(p, s, from, &start, &end, nullptr)) {
        buf_put(out, str_slice(s, from, start - from));
        from = end > start ? end : end + 1;
        if (end == start && start < s.len) {
            buf_put_byte(out, s.ptr[start]);
        }
    }
    if (from < s.len) {
        buf_put(out, str_slice(s, from, s.len));
    }
}
