// What chunk 2's commands keep of Go beside text.c's: strconv.Quote, a time
// as Forgejo gives it, a span as time.Duration prints it, a wall clock, and text/tabwriter as pr
// sets it up (minwidth 0, tabwidth 0, padding 2, spaces, no flags).
#include "internal.h"

#include "base/dates.h"
#include "base/utf8.h"

// --- Go's strconv.Quote -------------------------------------------------------------------------------

// Whether Go's strconv.IsPrint says no to r, as far as the house's text meets it: the controls, the
// separators but space, and the format characters text carries.
static bool pr_unprintable(uint32_t r) {
    return r < 0x20U || r == 0x7FU || (r >= 0x80U && r <= 0xA0U) || r == 0xADU || r == 0x1680U ||
           (r >= 0x2000U && r <= 0x200FU) || (r >= 0x2028U && r <= 0x202FU) || (r >= 0x205FU && r <= 0x206FU) ||
           r == 0x3000U || r == 0xFEFFU || (r >= 0xFFF9U && r <= 0xFFFBU);
}

void pr_quote(str s, struct buf *out) {
    buf_put_byte(out, '"');
    for (size_t i = 0; i < s.len;) {
        size_t n = 0;
        uint32_t r = utf8_decode(s, i, &n);
        if (r == UTF8_REPLACEMENT && n == 1) {
            buf_format(out, "\\x%02x", (unsigned)(unsigned char)s.ptr[i]);
            i++;
            continue;
        }
        if (r == '"' || r == '\\') {
            buf_put_byte(out, '\\');
            buf_put_byte(out, (char)r);
        } else if (!pr_unprintable(r)) {
            buf_put(out, str_slice(s, i, n));
        } else if (r == '\a') {
            buf_put(out, STR("\\a"));
        } else if (r == '\b') {
            buf_put(out, STR("\\b"));
        } else if (r == '\f') {
            buf_put(out, STR("\\f"));
        } else if (r == '\n') {
            buf_put(out, STR("\\n"));
        } else if (r == '\r') {
            buf_put(out, STR("\\r"));
        } else if (r == '\t') {
            buf_put(out, STR("\\t"));
        } else if (r == '\v') {
            buf_put(out, STR("\\v"));
        } else if (r < 0x20U || r == 0x7FU) {
            buf_format(out, "\\x%02x", (unsigned)r);
        } else {
            buf_format(out, "\\u%04x", (unsigned)r);
        }
        i += n;
    }
    buf_put_byte(out, '"');
}

// --- Times ------------------------------------------------------------------------------------------

int64_t pr_forgejo_time(str s, bool *ok) {
    struct date_moment m;
    *ok = false;
    if (!date_rfc3339_parse(s, &m)) {
        return PR_NO_TIME;
    }
    // Go's zero Time, and anything else before 1678, doesn't fit nanoseconds; none is Forgejo's.
    if (m.unix < -9223372035LL || m.unix > 9223372035LL) {
        return PR_NO_TIME;
    }
    // Forgejo's "none" is null, nothing or the zero time: a year after 2000 is a time (2001 began
    // at 978307200).
    *ok = m.unix >= 978307200LL;
    return (m.unix * 1000000000LL) + (int64_t)m.nanos;
}

int64_t pr_now_ns(void) {
    return platform_unix_ms() * 1000000LL;
}

void pr_took(int64_t d, struct buf *out) {
    if (d < 0) {
        d = 0;
    }
    // Go's Round(time.Second), halfway away from zero, then Duration's String.
    int64_t secs = d / 1000000000LL;
    if ((d % 1000000000LL) * 2 >= 1000000000LL) {
        secs++;
    }
    int64_t h = secs / 3600;
    int64_t m = secs / 60 % 60;
    int64_t s = secs % 60;
    if (h > 0) {
        buf_format(out, "%lldh%lldm%llds", (long long)h, (long long)m, (long long)s);
    } else if (m > 0) {
        buf_format(out, "%lldm%llds", (long long)m, (long long)s);
    } else {
        buf_format(out, "%llds", (long long)s);
    }
}

void pr_wall_clock(int64_t at, struct buf *out) {
    struct date_moment m = date_of_ns(at);
    m.offset = (int32_t)platform_utc_offset(m.unix);
    date_format(out, m, "3:04:05 PM");
}

// --- Go's text/tabwriter ------------------------------------------------------------------------------

#define PR_TABLE_PADDING 2

void pr_table_init(struct pr_table *t) {
    buf_init(&t->text, alloc_heap());
}

void pr_table_say(struct pr_table *t, const char *format, ...) {
    va_list args;
    va_start(args, format);
    buf_vformat(&t->text, format, args);
    va_end(args);
}

void pr_table_drop(struct pr_table *t) {
    buf_drop(&t->text);
}

// A line's cells: each tab-terminated cell, then the text after the last tab.
struct pr_table_line {
    str *cells;
    size_t count;
};

// Go's cell width: its runes (utf8.RuneCount).
static size_t pr_runes(str s) {
    return utf8_count(s);
}

struct pr_table_run {
    const struct pr_table_line *lines;
    size_t line_count;
    size_t *widths;
    size_t depth;
    struct pr_out w;
};

static void pr_table_write_lines(struct pr_table_run *r, size_t line0, size_t line1) {
    for (size_t i = line0; i < line1; i++) {
        const struct pr_table_line *l = &r->lines[i];
        for (size_t j = 0; j < l->count; j++) {
            str c = l->cells[j];
            r->w.write(r->w.context, c);
            if (j < r->depth) {
                for (size_t k = pr_runes(c); k < r->widths[j]; k++) {
                    r->w.write(r->w.context, STR(" "));
                }
            }
        }
        if (i + 1 < r->line_count) {
            r->w.write(r->w.context, STR("\n"));
        }
    }
}

// Go's Writer.format: each block of lines with a cell in this column is padded to its widest.
static void pr_table_format(struct pr_table_run *r, size_t line0, size_t line1) {
    size_t column = r->depth;
    size_t this = line0;
    while (this < line1) {
        if (column + 1 >= r->lines[this].count) {
            this++;
            continue;
        }
        pr_table_write_lines(r, line0, this);
        line0 = this;
        size_t width = 0;
        for (; this < line1 && column + 1 < r->lines[this].count; this++) {
            size_t cw = pr_runes(r->lines[this].cells[column]) + PR_TABLE_PADDING;
            width = cw > width ? cw : width;
        }
        r->widths[r->depth++] = width;
        pr_table_format(r, line0, this);
        r->depth--;
        line0 = this;
    }
    pr_table_write_lines(r, line0, line1);
}

void pr_table_flush(struct pr_table *t, struct pr_out w) {
    str text = buf_str(&t->text);
    if (text.len == 0) {
        return;
    }
    size_t line_count = 1;
    size_t tabs = 0;
    for (size_t i = 0; i < text.len; i++) {
        line_count += text.ptr[i] == '\n' ? 1 : 0;
        tabs += text.ptr[i] == '\t' ? 1 : 0;
    }
    struct pr_table_line *lines = ALLOC_ZEROED(alloc_heap(), struct pr_table_line, line_count);
    str *cells = ALLOC(alloc_heap(), str, line_count + tabs);
    size_t cell = 0;
    size_t from = 0;
    size_t li = 0;
    lines[0].cells = cells;
    for (size_t i = 0; i <= text.len; i++) {
        bool tab = i < text.len && text.ptr[i] == '\t';
        bool end = i == text.len || text.ptr[i] == '\n';
        if (!tab && !end) {
            continue;
        }
        cells[cell++] = str_slice(text, from, i - from);
        lines[li].count++;
        from = i + 1;
        if (end && i < text.len) {
            li++;
            lines[li].cells = &cells[cell];
        }
    }
    size_t *widths = ALLOC(alloc_heap(), size_t, tabs + 1);
    struct pr_table_run r = {.lines = lines, .line_count = line_count, .widths = widths, .w = w};
    pr_table_format(&r, 0, line_count);
    ALLOC_DROP(alloc_heap(), widths, tabs + 1);
    ALLOC_DROP(alloc_heap(), cells, line_count + tabs);
    ALLOC_DROP(alloc_heap(), lines, line_count);
    buf_clear(&t->text);
}
