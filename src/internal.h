// What pr's files share and the tools don't see.
#ifndef PR_INTERNAL_H
#define PR_INTERNAL_H

#include "pr.h"

#include <language.h>
#include <logline.h>
#include <platform.h>

// --- Errors (error.c) -----------------------------------------------------------------------------

// Sets err to kind with the text formatted.
[[gnu::format(printf, 3, 4)]] void pr_fail(struct pr_error *err, enum pr_kind kind, const char *format, ...);
// Sets err to forgejo-api's failure, its kind kept (forgejo_other is pr_other).
void pr_fail_forgejo(struct pr_error *err, const struct forgejo_error *f);
// Sets err to a plain failure with text.
void pr_fail_text(struct pr_error *err, str text);
// Go's fmt.Errorf(prefix+"%w", err): the prefix put before err's text, its kind kept.
[[gnu::format(printf, 2, 3)]] void pr_wrap(struct pr_error *err, const char *format, ...);
// Go's fmt.Errorf("%w"+suffix, err).
[[gnu::format(printf, 2, 3)]] void pr_then(struct pr_error *err, const char *format, ...);
// The sentinels.
void pr_fail_timed_out(struct pr_error *err);
void pr_fail_closed(struct pr_error *err);
void pr_fail_not_green(struct pr_error *err);
void pr_fail_no_ci(struct pr_error *err);

// A client of the home Forgejo, signed in (forgejo_client_new), into *c.
STATUS enum status pr_client(struct forgejo_client **c, struct pr_error *err);

// --- Text (text.c): the Go's string and time helpers --------------------------------------------

// A str of s, for a str's worth of a buf.
#define PR_S(b) buf_str(&(b))
// A buf from the heap with s in it.
struct buf pr_buf_of(str s);
// b emptied and set to s.
void pr_buf_set(struct buf *b, str s);
// Go's strings.TrimSpace.
str pr_trim(str s);
// Go's strings.Cut: before and after the first sep; false (s and "") without one.
bool pr_cut(str s, str sep, str *before, str *after);
// Go's strings.Contains, HasPrefix with the prefix taken off.
bool pr_contains(str s, str needle);
bool pr_strip_prefix(str s, str prefix, str *rest);
bool pr_strip_suffix(str s, str suffix, str *rest);
// Go's strings.ToLower over ASCII, appended.
void pr_lower(str s, struct buf *out);
// Go's path.Base (slash-separated).
str pr_path_base(str p);
// Go's strconv.Atoi where the Go ignores its error: 0 for what isn't a number, the limit for one
// out of range.
int64_t pr_atoi(str s);
// Whether s is one or more ASCII digits.
bool pr_digits(str s);
// A Unix time as Go's time.Parse(time.RFC3339, stamp) reads it, 0 when it can't.
int64_t pr_unix(str stamp);
// Go's time.Now().Unix().
int64_t pr_now_unix(void);
// Now in the PC's zone as "15:04:05" (Go's layout), appended.
void pr_now_clock(struct buf *out);
// A Unix time in the PC's zone as "15:04", appended.
void pr_clock_hm(int64_t unix_secs, struct buf *out);

// --- Patterns (re.c): the few read the Go's way, each compiled once -------------------------------

enum pr_pattern : uint8_t {
    pr_pattern_ticket,    // the OpenProject work package link
    pr_pattern_scanner,   // a security scanner's check name
    pr_pattern_log_stamp, // a job log line's timestamp
    pr_pattern_ansi,      // a terminal escape
    pr_pattern_error_word,
    pr_pattern_count,
};

// Whether the pattern matches s from at, and where its whole match and group 1 are (len 0 and
// ptr nullptr for a group that didn't take part); groups may be nullptr.
bool pr_match(enum pr_pattern p, str s, size_t at, size_t *start, size_t *end, str *group1);
// s with every match of p taken out, appended to out.
void pr_strip_pattern(enum pr_pattern p, str s, struct buf *out);

// --- Log lines (log.c) ----------------------------------------------------------------------------

// Go's Log.Warn(msg, key, value, ...): to the logger set, else to stderr.
void pr_warn(str msg, const struct logline_field *fields, size_t count);
// Whether a logger was set: strip-owner's process.
bool pr_logging(void);

// --- Runs (known.c) -------------------------------------------------------------------------------

// The run numbered number in repo, from pr_set_known_run's answer when it knows it.
STATUS enum status pr_lookup_run(struct forgejo_client *c, str repo, int64_t number, struct forgejo_run *out,
                                 struct pr_error *err);

// --- The caller's world (world.c) and the hold (hold.c) ------------------------------------------


// The world the caller runs in, into *mine (lang_mine_drop); failed outside every world.
STATUS enum status pr_world_connect(struct lang_mine *mine);
// The caller's pane as "%N", appended; nothing for a program in no pane.
void pr_world_pane(const struct lang_mine *mine, struct buf *out);
// Sets a tab option on the caller's tab, its failure let go.
void pr_world_set_tab_option(struct lang_mine *mine, str name, str label);
// The caller's pane for a note of session's ("" with no session), appended; read once a process.
void pr_session_pane(str session, struct buf *out);
// The tab option the hold's label is shown in.
#define PR_HOLD_OPTION "@claude-hold"
// Shows label as the session's hold without holding it.
void pr_show_hold(str label);

// --- The strip's record (note.c) ------------------------------------------------------------------

// Tells the strip what a read of the PR found: its state and detail, and read's other fields (the
// head, checks, times and stages it read; the caller's to drop). Title and url are read from
// Forgejo when either is empty. A failure is said on stderr, never returned.
void pr_note_read(struct forgejo_client *c, const struct pr_ref *r, str state, str detail, str title, str url,
                  struct sproto_note *read);
// pr_note_read with nothing else read.
void pr_note(struct forgejo_client *c, const struct pr_ref *r, str state, str detail, str title, str url);
// pr_note_read's send, its failure returned.
STATUS enum status pr_record(struct forgejo_client *c, const struct pr_ref *r, str state, str detail, str title,
                             str url, struct sproto_note *read, struct pr_error *err);

// --- A local checkout (git.c) ---------------------------------------------------------------------

// How many commits HEAD has that origin/<head> lacks in dir, into *ahead; why it can't tell,
// appended to why.
STATUS enum status pr_git_ahead(str dir, str head, int64_t *ahead, struct buf *why);
// Fetches origin's head branch into dir's origin/<head>.
STATUS enum status pr_git_fetch(str dir, str head, struct buf *why);

// --- The statuses on a head (forgejo_read.c) -------------------------------------------------------

// The status a job that never ran is given here.
#define PR_ABANDONED "abandoned"
// The description of a job's status while a condition holds it.
#define PR_BLOCKED_JOB "Blocked by required conditions"
// How long a merge commit may go with no release run before the strip stops waiting for one.
#define PR_RELEASE_WAIT 300
// anvil's batch context, whose run isn't the PR's own.
#define PR_BATCH_CONTEXT "anvil / delivery"
// The set's test, as anvil writes it on every member's head.
#define PR_SET_TEST_CONTEXT "anvil / group"

// What a read found, so the verdicts on it agree with the ready block.
struct pr_ci_result {
    bool open;
    int64_t failing;
    int64_t pending;
};

bool pr_is_draft(const struct forgejo_pr *p);
// MERGED, CLOSED or OPEN.
str pr_pr_state(const struct forgejo_pr *p);
bool pr_conflicted(const struct forgejo_pr *p);
// Counts a status into pending, failing (anything but success, skipped, warning and pending) and
// neutral (warning).
void pr_tally_one(const struct forgejo_status *s, int64_t *pending, int64_t *failing, int64_t *neutral);
void pr_tally(const struct forgejo_status_list *statuses, int64_t *pending, int64_t *failing, int64_t *neutral);
// The run a status's page is of, -1 for none.
int64_t pr_status_run(str url);
// The run a status is of, 0 for none or anvil's batch.
int64_t pr_run_number(const struct forgejo_status *s);
// A run's state, for pr_mark_abandoned.
typedef enum status pr_run_state_fn(void *context, int64_t run, struct buf *state, struct pr_error *err);
// Marks PR_ABANDONED the pending statuses of a run blocked everywhere that ended failed or
// cancelled.
STATUS enum status pr_mark_abandoned(struct forgejo_status_list *statuses, pr_run_state_fn *run_state, void *context,
                                     struct pr_error *err);
// Moves all's statuses to ci, but anvil's newest into *queue (*has_queue); all is emptied.
void pr_split_queue(struct forgejo_status_list *all, struct forgejo_status_list *ci, struct forgejo_status *queue,
                    bool *has_queue);
// The head's statuses split from anvil's, the dead runs' marked abandoned.
STATUS enum status pr_head_statuses(struct forgejo_client *c, str repo, str sha, struct forgejo_status_list *ci,
                                    struct forgejo_status *queue, bool *has_queue, struct pr_error *err);
// The fixed read status prints.
STATUS enum status pr_forgejo_read(const struct pr_ref *r, str local_dir, struct pr_out w,
                                   struct pr_ci_result *result, struct pr_error *err);
// The SET or LINKS section of a read; a failure said in its place.
void pr_set_lines(struct forgejo_client *c, str repo, const struct forgejo_pr *pr, struct pr_out w);
// Refuses a head whose checks aren't all in and passing.
STATUS enum status pr_require_settled(const struct forgejo_status_list *statuses, struct pr_error *err);
// Brings a branch up to its base: a rebase for a base under ours/, else a merge.
STATUS enum status pr_update_branch(struct forgejo_client *c, str repo, int64_t n, str base, struct pr_error *err);
// Lands head; *elsewhere when it failed because the PR merged meanwhile.
STATUS enum status pr_land_or_merged(struct forgejo_client *c, const struct pr_ref *r, str head, bool *elsewhere,
                                     struct pr_error *err);
// How a PR is handed over, for pr_ready_on.
typedef enum status pr_hand_fn(const struct pr_ref *r, struct pr_error *err);
STATUS enum status pr_ready_on(struct forgejo_client *c, const struct pr_ref *r, const struct pr_ready_options *opt,
                               struct pr_out w, pr_hand_fn *hand, struct pr_error *err);
// The fresh loop's look at an open PR, said to w; false once it merged or closed.
bool pr_forgejo_fresh(const struct pr_ref *r, struct pr_out w);

// The checks watch waits on.
struct pr_ci {
    struct forgejo_client *c;
    const struct pr_ref *r;
    struct buf base;
};
// One poll's look at the head.
struct pr_head_checks {
    struct buf sha;
    struct buf title;
    struct buf url;
    int64_t total;
    bool busy;
    struct buf counts;
};
void pr_head_checks_drop(struct pr_head_checks *p);
STATUS enum status pr_ci_mark(const struct pr_ci *ci, uint64_t *mark, struct pr_error *err);
STATUS enum status pr_ci_pause(const struct pr_ci *ci, uint64_t mark, bool busy, uint64_t deadline_ms,
                               struct pr_error *err);
STATUS enum status pr_ci_poll(struct pr_ci *ci, struct pr_head_checks *out, struct pr_error *err);
STATUS enum status pr_ci_expects(const struct pr_ci *ci, str sha, bool *expects, struct pr_error *err);
str pr_ci_why_none(const struct pr_ci *ci, str sha);

// --- Checks and stages (checks.c) -----------------------------------------------------------------

void pr_check_name(str context, struct buf *out);
int64_t pr_took_seconds(str description);
void pr_forgejo_checks(const struct forgejo_status_list *statuses, struct sproto_note *n);
STATUS enum status pr_run_span(struct forgejo_client *c, str repo, const struct forgejo_status_list *statuses,
                               int64_t *started, int64_t *stopped, struct pr_error *err);
void pr_read_stages(struct forgejo_client *c, str repo, const struct forgejo_pr *p,
                    const struct forgejo_status_list *statuses, struct sproto_note *st);
void pr_merge_stages(struct forgejo_client *c, str repo, str merge, int64_t merged, struct sproto_note *st);
void pr_release_run(str repo, const struct forgejo_status_list *statuses, struct buf *out);
STATUS enum status pr_recent_timings(str repo, struct sproto_timings *out, struct pr_error *err);

// --- Failures' log lines (logs.c) -----------------------------------------------------------------

void pr_log_lines(str raw, struct forgejo_strings *out);
void pr_error_lines(const struct forgejo_strings *lines, struct forgejo_strings *out);
bool pr_job_url(str url, int64_t *run, int64_t *job);
const struct forgejo_job *pr_job_at(const struct forgejo_job_list *jobs, int64_t index);
void pr_called_jobs(const struct forgejo_job *j, struct forgejo_strings *out);
void pr_plain_needs(const struct forgejo_job *j, struct forgejo_strings *out);
void pr_no_log_reason(const struct forgejo_job *j, str err, struct buf *out);
STATUS enum status pr_run_jobs(struct forgejo_client *c, str repo, int64_t index, struct forgejo_job_list *out,
                               struct pr_error *err);
void pr_write_failures(struct forgejo_client *c, str repo, const struct forgejo_status_list *statuses,
                       struct pr_out w);

// --- The read's helpers (status.c), ready (ready.c), watch (watch.c), land (land.c) --------------

str pr_draft_detail(int64_t checks);
void pr_ready_block(struct pr_out w, str base, str behind, str head, str local_dir, int64_t checks, int64_t failing,
                    int64_t pending, int64_t neutral, int64_t scanners, int64_t scan_bad);
// A comment's first line, cut to 100 characters, appended.
void pr_first_line(str body, struct buf *out);
// A timestamp as local "15:04", or as it is when it isn't one; appended.
void pr_clock(str stamp, struct buf *out);

void pr_wait_for_head_to_move(const struct pr_ref *r, str before);
STATUS enum status pr_check_local(str local_dir, str head, struct pr_error *err);

uint64_t pr_poll_every_ms(void);
// When a watch stops waiting.
struct pr_settle {
    uint64_t timeout_ms;
    uint64_t deadline_ms;
    struct buf sha;
    uint64_t since_ms;
    int64_t last;
    int expected; // -1 not asked yet
};
void pr_settle_init(struct pr_settle *s, uint64_t timeout_ms, uint64_t now_ms);
void pr_settle_drop(struct pr_settle *s);
// Whether the watch is done, with *stopped and err when it ended on an error.
bool pr_settle_step(struct pr_settle *s, uint64_t now_ms, const struct pr_head_checks *p, const struct pr_ci *ci,
                    bool *stopped, struct pr_error *err);
STATUS enum status pr_verdict(const struct pr_error *stopped, const struct pr_ci_result *ci, struct pr_error *err);

STATUS enum status pr_default_branch(struct forgejo_client *c, str repo, struct buf *out, struct pr_error *err);
STATUS enum status pr_hand_on(struct forgejo_client *c, const struct pr_ref *r, struct pr_error *err);

#endif
