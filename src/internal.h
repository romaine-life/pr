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

// --- More of Go (gotext.c) ------------------------------------------------------------------------

// Go's strconv.Quote, appended.
void pr_quote(str s, struct buf *out);
// Go's base64.StdEncoding.DecodeString, appended; false where Go fails.
bool pr_base64_std(str s, struct buf *out);
// A moment as nanoseconds since 1970; Go's zero Time is PR_NO_TIME, before every other.
#define PR_NO_TIME INT64_MIN
// One of Forgejo's times (times.go's forgejoTime): *ok only for a year after 2000, as a step not
// yet started or stopped has none, which Forgejo sends as null, nothing or the zero time. What
// parses is returned whatever *ok says; what doesn't is PR_NO_TIME.
int64_t pr_forgejo_time(str s, bool *ok);
// Go's time.Now(), to the millisecond.
int64_t pr_now_ns(void);
// A span of nanoseconds to the second, as "2m54s" (negative is 0s), appended.
void pr_took(int64_t d, struct buf *out);
// A moment as a wall clock in the PC's zone, "3:04:05 PM", appended.
void pr_wall_clock(int64_t at, struct buf *out);

// --- A workflow file (goyaml.c): go-yaml's Unmarshal into skipped.go's types -------------------------

// go-yaml's node kinds.
enum pr_yaml_kind : uint8_t {
    pr_yaml_zero,
    pr_yaml_document,
    pr_yaml_sequence,
    pr_yaml_mapping,
    pr_yaml_scalar,
    pr_yaml_alias,
};
// No node: what a job's missing `if` or `needs` is.
#define PR_YAML_NONE SIZE_MAX
// A yaml.Node as skipped.go reads one, in the doc's nodes: its kind, value and items (their ids).
struct pr_yaml_node {
    enum pr_yaml_kind kind;
    uint32_t style;
    struct buf tag;
    struct buf value;
    int64_t line;
    size_t *content;
    size_t content_len;
    size_t content_cap;
    size_t alias; // an alias's anchored node
};
// One job of a workflow (skipped.go's workflowJob), by its key; if_node and needs are node ids.
struct pr_workflow_job {
    struct buf key;
    struct buf name;
    size_t if_node;
    size_t needs;
    struct buf uses;
};
// A workflow (skipped.go's workflowDoc): its jobs in the file's order, and every node read.
struct pr_workflow {
    struct pr_yaml_node *nodes;
    size_t node_count;
    size_t node_cap;
    bool has_jobs;
    struct pr_workflow_job *jobs;
    size_t job_count;
    size_t job_cap;
};
// go-yaml's yaml.Unmarshal(data, &doc) into *doc; false with Go's error appended to err (the doc
// may hold what was read before it). pr_workflow_drop it either way.
bool pr_workflow_read(str data, struct pr_workflow *doc, struct buf *err);
void pr_workflow_drop(struct pr_workflow *w);
// Node id of the doc, an empty node for PR_YAML_NONE.
const struct pr_yaml_node *pr_workflow_node(const struct pr_workflow *w, size_t id);
// The job keyed key, or nullptr.
const struct pr_workflow_job *pr_workflow_job(const struct pr_workflow *w, str key);

// --- Patterns (re.c): the few read the Go's way, each compiled once -------------------------------

enum pr_pattern : uint8_t {
    pr_pattern_ticket,    // the OpenProject work package link
    pr_pattern_scanner,   // a security scanner's check name
    pr_pattern_log_stamp, // a job log line's timestamp
    pr_pattern_ansi,      // a terminal escape
    pr_pattern_error_word,
    pr_pattern_status_check, // a condition naming a status function
    pr_pattern_runner_line,  // the runner a job log's first line names
    pr_pattern_work_package,
    pr_pattern_version_tag,
    pr_pattern_commit_tag,
    pr_pattern_pseudo_commit,
    pr_pattern_next_trigger,
    pr_pattern_module_line,
    pr_pattern_go_mod_path,
    pr_pattern_batch_run_page,
    pr_pattern_batch_named,
    pr_pattern_answer_line,
    pr_pattern_upgraded_line,
    pr_pattern_install_line,
    pr_pattern_step_line,
    pr_pattern_count,
};

// Whether the pattern matches s, with groups[0] its whole match and groups[i] group i (empty for a
// group that didn't take part), as many as count.
bool pr_match_groups(enum pr_pattern p, str s, str *groups, size_t count);
// s with every byte a pattern reads as more than itself escaped (Go's regexp.QuoteMeta), appended.
void pr_pattern_quote(str s, struct buf *out);
// pr_match_groups for a pattern made at the call; false for one that doesn't compile.
bool pr_match_text(str pattern, str s, str *groups, size_t count);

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
// The pull request run number in repo was for (MQ-69): its number for a pull_request run, whose
// prettyref is "#<n>"; -1 for a run of another event; 0 for a run Forgejo doesn't know. Read from
// Forgejo once a run: strip-owner's known runs don't carry it, and it never changes.
STATUS enum status pr_run_pr(struct forgejo_client *c, str repo, int64_t number, int64_t *pr, struct pr_error *err);

// --- The caller's world (world.c) and the hold (hold.c) ------------------------------------------

// The world the caller runs in, into *mine (pr_world_let_go); failed outside every world. In the
// world's own process, on pr's run thread, the World it was handed (lang_world_current) with the
// caller's pane (ORD-1004).
STATUS enum status pr_world_connect(struct lang_mine *mine);
// Lets go of what pr_world_connect gave: a World it dialled is closed and freed, the app's own left
// to entry.
void pr_world_let_go(struct lang_mine *mine);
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
// The head's statuses split from anvil's, the dead runs' marked abandoned. With pr, only pull
// request pr's own runs' statuses (MQ-69): the commit's are every run's on it, and a pull request
// opened again on a closed one's head would read the closed one's as its own. 0 for a commit's.
STATUS enum status pr_head_statuses(struct forgejo_client *c, str repo, str sha, int64_t pr,
                                    struct forgejo_status_list *ci, struct forgejo_status *queue, bool *has_queue,
                                    struct pr_error *err);
// The fixed read status prints, with its own client or with c.
STATUS enum status pr_forgejo_read(const struct pr_ref *r, str local_dir, struct pr_out w,
                                   struct pr_ci_result *result, struct pr_error *err);
STATUS enum status pr_forgejo_read_on(struct forgejo_client *c, const struct pr_ref *r, str local_dir,
                                      struct pr_out w, struct pr_ci_result *result, struct pr_error *err);
// pr_status with c.
STATUS enum status pr_status_on(struct forgejo_client *c, const struct pr_ref *r, str local_dir, struct pr_out w,
                                struct pr_error *err);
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
    // A check failed: the watch ends at once (SES-1011), naming the failed and the still pending
    // checks, each list joined by ", ".
    int64_t failing;
    struct buf failed;
    struct buf waiting;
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

// --- Failures' log lines (logs.c) -----------------------------------------------------------------

void pr_log_lines(str raw, struct forgejo_strings *out);
void pr_error_lines(const struct forgejo_strings *lines, struct forgejo_strings *out);
bool pr_job_url(str url, int64_t *run, int64_t *job);
const struct forgejo_job *pr_job_at(const struct forgejo_job_list *jobs, int64_t index);
void pr_called_jobs(const struct forgejo_job *j, struct forgejo_strings *out);
void pr_plain_needs(const struct buf *needs, size_t count, struct forgejo_strings *out);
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

// --- pull-request logs (logs.c) -------------------------------------------------------------------

// Jobs picked from a list, pointing into it.
struct pr_jobs {
    const struct forgejo_job **items;
    size_t len;
    size_t cap;
};
void pr_jobs_push(struct pr_jobs *l, const struct forgejo_job *j);
void pr_jobs_drop(struct pr_jobs *l);
// Run numbers.
struct pr_runs {
    int64_t *items;
    size_t len;
    size_t cap;
};
void pr_runs_push(struct pr_runs *l, int64_t n);
bool pr_runs_has(const struct pr_runs *l, int64_t n);
void pr_runs_drop(struct pr_runs *l);
// picked and the jobs their reusable-workflow calls ran, each once, appended to out.
void pr_with_called(const struct pr_jobs *picked, const struct forgejo_job_list *all, struct pr_jobs *out);
// A run or job page of the home Forgejo: its repo (in s), run and job (-1 for none).
bool pr_run_url(str s, str *repo, int64_t *run, int64_t *job);
// The run numbers t covers: a pull request's are those its head's checks name, in order.
STATUS enum status pr_target_runs(struct forgejo_client *c, const struct pr_log_target *t, struct pr_runs *out,
                                  struct pr_error *err);
// Every job of runs, appended to out.
STATUS enum status pr_list_jobs(struct forgejo_client *c, str repo, const struct pr_runs *runs,
                                struct forgejo_job_list *out, struct pr_error *err);
// The jobs the target or opt names, else the running and failed ones, else all.
STATUS enum status pr_named(const struct forgejo_job_list *jobs, const struct pr_log_target *t,
                            const struct pr_log_options *opt, struct pr_jobs *out, struct pr_error *err);
// pr_named with the jobs a named call ran, unless one step is asked for.
STATUS enum status pr_chosen(const struct forgejo_job_list *jobs, const struct pr_log_target *t,
                             const struct pr_log_options *opt, struct pr_jobs *out, struct pr_error *err);
// Whether a follow is done: no picked job still to run, a blocked one counting as done once a job
// of the run failed or was cancelled.
bool pr_settled(const struct pr_jobs *picked, const struct forgejo_job_list *all);
// pr_not_green naming the picked jobs that didn't pass.
STATUS enum status pr_follow_verdict(const struct pr_jobs *picked, struct pr_error *err);
STATUS enum status pr_logs_on(struct forgejo_client *c, const struct pr_log_target *t,
                              const struct pr_log_options *opt, struct pr_out w, struct pr_error *err);

// --- Why a job was skipped (skipped.c) ------------------------------------------------------------

// The repo whose shared suites a repo on them runs (PIPT-12).
#define PR_SUITES_REPO "romaine-life/pipeline-templates"
struct pr_skip_run;
struct pr_skip_file;
// Reads skipped jobs' reasons, keeping the runs and workflow files it read.
struct pr_skip_reader {
    struct forgejo_client *c;
    struct pr_skip_run *runs;
    size_t run_count;
    size_t run_cap;
    struct pr_skip_file *files;
    size_t file_count;
    size_t file_cap;
};
void pr_skip_reader_init(struct pr_skip_reader *r, struct forgejo_client *c);
void pr_skip_reader_drop(struct pr_skip_reader *r);
// Why j, of all, was skipped, as a line, appended; a failure to tell is said in the line.
void pr_skip_reason(struct pr_skip_reader *r, str repo, const struct forgejo_job *j,
                    const struct forgejo_job_list *all, struct buf *out);
// A job's `if` as shown, its ${{ }} taken off and spaces run together, appended.
void pr_condition(str raw, struct buf *out);
// A node read as a string or a list of strings, appended.
void pr_str_list(const struct pr_workflow *doc, size_t node, struct forgejo_strings *out);
// The workflow job a listed job's name is, or nullptr.
const struct pr_workflow_job *pr_find_job(const struct pr_workflow *doc, str listed);

// --- Where a run's time went (times.c) ------------------------------------------------------------

// A job with its steps and when it was ready to run, started and stopped (PR_NO_TIME for unknown).
struct pr_timed_job {
    struct forgejo_job job;
    int64_t ready;
    int64_t started;
    int64_t stopped;
};
// When j's first step started and its last stopped.
void pr_job_span(const struct forgejo_job *j, int64_t *started, int64_t *stopped);
// Whether a job named name is what a need names: the job, or one of a matrix job's.
bool pr_needed_by(str name, str need);
// When jobs[i] could run: its run's creation, or the last of its needs to stop.
int64_t pr_ready_at(const struct pr_timed_job *jobs, size_t count, size_t i, int64_t created, size_t depth);
// A job's name cut to 48 characters, appended.
void pr_shown_name(str name, struct buf *out);
// Whether a run, job or step of this status is still to end.
bool pr_unfinished(str status);
// pr_took with " so far", appended.
void pr_so_far(int64_t d, struct buf *out);
// listed's jobs (moved out of it; it is emptied) with their spans, each with a task read whole
// where wanted says (nullptr: every one); pr_timed_jobs_drop them.
STATUS enum status pr_timed_jobs(struct forgejo_client *c, str repo, struct forgejo_job_list *listed,
                                 bool (*wanted)(void *context, const struct forgejo_job *j), void *context,
                                 struct pr_timed_job **out, size_t *count, struct pr_error *err);
void pr_timed_jobs_drop(struct pr_timed_job *jobs, size_t count);
STATUS enum status pr_times_on(struct forgejo_client *c, const struct pr_log_target *t, str job, int64_t now,
                               struct pr_out w, struct pr_error *err);

// --- Rerun (rerun.c), runners (runners.c), the queue (ciqueue.c) ----------------------------------

// Whether a job's need is the job called name, under a reusable workflow's namespace or not.
bool pr_is_need(str need, str name);
// The failed jobs no other failed job is needed by, appended.
void pr_first_failures(const struct forgejo_job_list *jobs, struct pr_jobs *out);
// The jobs that need j, directly or through another, appended.
void pr_dependents(const struct forgejo_job_list *jobs, const struct forgejo_job *j, struct forgejo_strings *out);
// The web page of j's run.
str pr_run_link(const struct forgejo_job *j);
STATUS enum status pr_rerun_on(struct forgejo_client *c, const struct pr_log_target *t, str job, struct pr_out w,
                               struct pr_error *err);
STATUS enum status pr_runners_on(struct forgejo_client *c, const struct pr_log_target *t, str job, struct pr_out w,
                                 struct pr_error *err);
STATUS enum status pr_ci_queue_on(struct forgejo_client *c, int64_t now, struct pr_out w, struct pr_error *err);

// --- golang.org/x/mod/semver (gosemver.c) ---------------------------------------------------------

bool pr_semver_valid(str v);
// -1, 0 or 1; an invalid version is less than any valid one.
int pr_semver_compare(str v, str w);

// --- What a delivery reads without asking (deliverwords.c) ----------------------------------------

// Go's path.Dir and path.Join (of two), appended.
void pr_path_dir(str p, struct buf *out);
void pr_path_join(str a, str b, struct buf *out);
// Go's strings.EqualFold over ASCII.
bool pr_equal_fold(str a, str b);
// workflows.go's unquote (spaces, then quotes, trimmed) and a line's leading spaces.
str pr_unquote(str s);
size_t pr_indent(str l);
// Reads `a` or `[a, 'b']` into out; false for a shape it doesn't read.
bool pr_flow_list(str s, struct forgejo_strings *out);
// Whether branch matches one of GitHub's filter globs; *known false for a glob with more than * and **.
bool pr_matches_any(const struct buf *globs, size_t count, str branch, bool *known);
// A workflow's on: as each event and its filters (key to values).
struct pr_filter {
    struct buf key;
    struct forgejo_strings values;
};
struct pr_event {
    struct buf name;
    struct pr_filter *filters;
    size_t len;
    size_t cap;
};
struct pr_events {
    struct pr_event *items;
    size_t len;
    size_t cap;
};
// Reads a workflow's on: in the block and flow shapes GitHub's docs use; false for another.
bool pr_on_events(str text, struct pr_events *out);
void pr_events_drop(struct pr_events *e);
const struct pr_event *pr_event_get(const struct pr_events *e, str name);
const struct pr_filter *pr_filter_get(const struct pr_event *ev, str key);
// Whether a workflow's push trigger has a paths filter.
bool pr_push_path_filtered(str workflow);
// The name Forgejo gives a workflow's statuses: its top-level name:, else file.
str pr_workflow_title(str workflow, str file);
// Whether a push to branch runs the workflow (AGENT-244).
bool pr_push_runs_on(str workflow, str branch);
// A workflow's on: block, appended.
void pr_triggers(str workflow, struct buf *out);
// Whether a workflow names module itself, not a longer path beginning with it.
bool pr_names(str workflow, str module);
// The version a go.mod requires module at, "" for none.
str pr_required(str gomod, str module);
// Compares release tags by their numbers (AGT-29); module versions as Go does.
bool pr_at_least(str have, str want);
bool pr_go_at_least(str have, str want);
// A version as a notice names it: a commit by its short form; appended.
void pr_shown_version(str version, struct buf *out);
// What a repo's topics say (PIPT-78): its suites, its other topics, and what applies it.
struct pr_repo_topics {
    struct forgejo_strings suites;
    struct forgejo_strings topics;
    bool nas;
    struct buf applier;
};
void pr_read_topics(const struct buf *topics, size_t count, struct pr_repo_topics *out);
void pr_repo_topics_drop(struct pr_repo_topics *e);
bool pr_has_suite(const struct pr_repo_topics *e, str s);
bool pr_has_topic(const struct pr_repo_topics *e, str s);
// The release run's job that delivers the repo to the home PCs, "" for none (AHT-231).
str pr_delivery_job(const struct pr_repo_topics *e);
// Whether a suite of the repo runs on a push; the suite workflow that releases it on one, "".
bool pr_pushes(const struct pr_repo_topics *e);
str pr_publisher(const struct pr_repo_topics *e);
// A run's page on the home Forgejo, appended.
void pr_run_page(str repo, int64_t number, struct buf *out);
// The workflow a run's status belongs to.
str pr_workflow_of(const struct forgejo_status *s);
// A run with a failed job, and whether a killed runner left it blocked for good.
struct pr_failed_run {
    int64_t number;
    struct buf url;
    bool dead;
};
struct pr_failed_runs {
    struct pr_failed_run *items;
    size_t len;
    size_t cap;
};
void pr_failed_runs_drop(struct pr_failed_runs *l);
struct pr_failed_run *pr_failed_runs_push(struct pr_failed_runs *l, str repo, int64_t number, bool dead);
const struct pr_failed_run *pr_failed_run_of(const struct pr_failed_runs *l, int64_t number);
void pr_failed_runs_sort(struct pr_failed_runs *l);
// The runs the statuses name with a failed job, by number, appended.
void pr_failed_runs(str repo, const struct forgejo_status_list *statuses, struct pr_failed_runs *out);
// Names failed runs by number, each linked to its page; appended.
void pr_run_links(const struct pr_failed_runs *runs, struct buf *out);
// The commits that hold sha among those a branch gained after it (newest first), oldest first.
void pr_holders(const struct forgejo_commit_list *commits, str sha, struct forgejo_strings *out);
// The run number a run's page names, 0 for none.
int64_t pr_page_number(str page);
// anvil's delivery status among a commit's statuses, or nullptr; the batch run it links (0 for
// none); the landing it names ("a landing"); and the batch as a notice names it (appended).
const struct forgejo_status *pr_batch_status(const struct forgejo_status_list *statuses);
int64_t pr_batch_run(const struct forgejo_status *s);
str pr_landing(const struct forgejo_status *s);
void pr_batch_link(const struct forgejo_status *s, struct buf *out);
// What a delivery job's log says of one PC.
struct pr_pc_word {
    bool seen;
    struct buf version;
    bool up_to_date;
    bool away;
    struct buf failed;
    size_t lines;
    bool answered;
    struct buf answer_tag;
    struct buf refused;
    struct buf err; // its first "error: " line
};
// A delivery job's log read for each of pcs (out has count words, zeroed), for tool, the app repo
// releases (pr_pc_words_drop them).
void pr_delivery_words(str log, const struct buf *pcs, size_t count, str tool, str repo, struct pr_pc_word *out);
void pr_pc_words_drop(struct pr_pc_word *w, size_t count);

// --- Following a delivery (deliver.c, delivered.c, pcs.c) ------------------------------------------

#define PR_WORKFLOW_DIR ".forgejo/workflows/"
// A copy of a record of type t (by its JSON), into to, which owns nothing yet.
void pr_record_copy(const struct decl_type *t, const void *from, void *to);
// Whether e is Forgejo saying a thing isn't there.
bool pr_not_found(const struct pr_error *e);
// What repo's topics say, and whether it is on the suites; a repo Forgejo doesn't have is on none.
STATUS enum status pr_look_suites(const struct pr_look *l, str repo, struct pr_repo_topics *e, bool *listed,
                                  struct pr_error *err);
// The statuses on a merge commit, the runs a killed runner left blocked for good marked abandoned.
STATUS enum status pr_merge_statuses(const struct pr_look *l, str repo, str sha, struct forgejo_status_list *out,
                                     struct pr_error *err);
// Every run on sha, newest first, a dispatched one and any the statuses name included, each with its
// number (releaserun.go).
STATUS enum status pr_look_commit_runs(const struct pr_look *l, str repo, str sha,
                                       const struct forgejo_status_list *statuses, struct forgejo_run_list *out,
                                       struct pr_error *err);
// Run number from runs where it is listed, else as Forgejo answers; into *out (a copy).
STATUS enum status pr_run_state(const struct pr_look *l, str repo, int64_t number, const struct forgejo_run_list *runs,
                                struct forgejo_run *out, struct pr_error *err);
// For each workflow whose run on the merge commit failed or was cancelled, the run that carries it
// (delivered.go): held names them all once each has one; going says a run that could is still
// going; failed gets the failed runs the session hears of.
STATUS enum status pr_carried(const struct pr_look *l, str repo, str branch, str sha,
                              const struct forgejo_status_list *statuses, struct buf *held, bool *going,
                              struct pr_failed_runs *failed, struct pr_error *err);
// What the runs on the merge commit said they delivered, and the run that said it; appended.
STATUS enum status pr_main_delivered(const struct pr_look *l, str repo, str sha, struct buf *delivered,
                                     struct buf *page, struct pr_error *err);
// The PCs tool's release at tag in repo goes to, sorted, and of them those checked out (pcs.go).
STATUS enum status pr_look_pcs(const struct pr_look *l, str repo, str tag, str tool, struct forgejo_strings *pcs,
                               struct forgejo_strings *away, struct pr_error *err);
// What at-update installs repo's release at tag as, where this PC hasn't installed it; appended.
void pr_tool_of(const struct pr_look *l, str repo, str tag, struct buf *out);
// Reads each home PC's word of installing t's release into t's pcs; *done when every PC has it
// or is checked out; problem gets what the session hears (pcwords.go).
STATUS enum status pr_on_pcs(const struct pr_look *l, const struct sproto_note *n, struct sproto_target *t,
                             bool *done, struct buf *problem, struct pr_error *err);

// --- A delivery's steps, across deliver*.c (deliver.go) --------------------------------------------

// Workflows strip-owner starts.
#define PR_RELEASE_WORKFLOW "release.yml"
#define PR_BUMP_WORKFLOW "dispatch.yml"
// A target's needs as its module and the version it needs ("" for none).
void pr_needs_split(str needs, str *module, str *version);
// A problem with t's facts for Claude under it, appended.
void pr_with_facts(str problem, const struct sproto_target *t, struct buf *out);
// A notice of a run strip-owner started for t that ended some way it can't carry on from; how says
// what happened. out is initialised here.
void pr_own_run(const struct sproto_note *n, const struct sproto_target *t, str how, struct sproto_notice *out);
// A notice that strip-owner couldn't start repo's workflow, appended.
void pr_couldnt_start(const struct sproto_note *n, str repo, str workflow, const struct pr_error *e, struct buf *out);
// The command a session runs to have strip-owner rerun n's release (AHT-139), appended.
void pr_rerun_command(const struct sproto_note *n, struct buf *out);
// s without its carriage returns, appended.
void pr_no_cr(str s, struct buf *out);
// The oldest release whose commit holds sha, nullptr for none.
STATUS enum status pr_holding(const struct pr_look *l, str repo, str sha, int64_t merged,
                              const struct forgejo_release_list *releases, const struct forgejo_release **found,
                              struct pr_error *err);
// Whether the go.mod in mod_path at ref requires module at version or newer.
STATUS enum status pr_carries(const struct pr_look *l, str repo, str ref, str mod_path, str module, str version,
                              bool *out, struct pr_error *err);
// Whether Forgejo's copy of a GitHub module taken up by commit holds it; missing gets the repo it
// lacks.
STATUS enum status pr_copied(const struct pr_look *l, str module, str version, bool *copied, struct buf *missing,
                             struct pr_error *err);
// Whether a repo's release workflow only runs when started (AGT-30).
STATUS enum status pr_hand_run(const struct pr_look *l, str repo, str branch, bool *out, struct pr_error *err);
// The workflow a push to branch runs that can also be started (appended), and whether a push runs any.
STATUS enum status pr_push_workflow(const struct pr_look *l, str repo, str branch, struct buf *workflow, bool *pushes,
                                    struct pr_error *err);
// Follows a workflow strip-owner started for t; problem gets what the session hears.
STATUS enum status pr_started(const struct pr_look *l, const struct sproto_note *n, struct sproto_target *t,
                              str branch, str module, str version, int64_t now, struct buf *problem,
                              struct pr_error *err);
// Settles a target whose main carries the module; unreleased is the take-up run strip-owner started.
STATUS enum status pr_took_up(const struct pr_look *l, const struct sproto_note *n, struct sproto_target *t,
                              str branch, str unreleased, int64_t now, struct buf *problem, struct pr_error *err);
// What a target on the suites hears while its main doesn't carry the module.
STATUS enum status pr_bump_refused(const struct pr_look *l, const struct sproto_note *n,
                                   const struct sproto_target *t, str branch, str module, str version,
                                   struct buf *problem, struct pr_error *err);
// Says t, a repo on the suites listed to take a module up, is no target (SO-8).
STATUS enum status pr_no_take_up(const struct pr_look *l, const struct sproto_note *n,
                                 const struct sproto_target *targets, size_t count, const struct sproto_target *t,
                                 bool *out, struct pr_error *err);
// Settles a release run strip-owner started that passed (AGT-20).
STATUS enum status pr_passed(const struct pr_look *l, const struct sproto_note *n, struct sproto_target *t,
                             str run_url, struct pr_error *err);
// The repos that take t's release up, into more's targets.
STATUS enum status pr_downstream(const struct pr_look *l, const struct sproto_target *t,
                                 const struct sproto_target *have, size_t count, int64_t now,
                                 struct sproto_delivery *more, struct pr_error *err);
// Looks at what the home cluster runs from t's repo (AGENT-234).
STATUS enum status pr_deployed(const struct pr_look *l, const struct sproto_note *n, struct sproto_target *t,
                               struct buf *problem, struct pr_error *err);
// Looks at what t's repo's applier runs of it (AHT-177).
STATUS enum status pr_on_applier(const struct pr_look *l, const struct sproto_note *n, struct sproto_target *t,
                                 struct buf *problem, struct pr_error *err);

#endif
