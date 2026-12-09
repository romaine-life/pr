// Where pr's few log lines go (log.go): stderr for a pull-request subcommand, strip-owner's log
// once strip-owner points them there (AHT-204).
#include "internal.h"

#include <stdatomic.h>

static _Atomic(struct logline_logger *) pr_log;

void pr_set_log(struct logline_logger *log) {
    atomic_store(&pr_log, log);
}

bool pr_logging(void) {
    return atomic_load(&pr_log) != nullptr;
}

void pr_warn(str msg, const struct logline_field *fields, size_t count) {
    struct logline_logger *log = atomic_load(&pr_log);
    if (log != nullptr) {
        logline_warn(log, msg, fields, count);
        return;
    }
    struct buf line;
    buf_init(&line, alloc_heap());
    logline_format(&line, logline_now(), platform_process_id(), logline_level_warn, msg, fields, count);
    buf_put_byte(&line, '\n');
    struct error ignored;
    (void)platform_stderr_write(buf_str(&line), &ignored);
    buf_drop(&line);
}
