// The PR engine the house's pull-request tools and strip-owner run on (ix/pr): one fixed read of a
// pull request's state on the home Forgejo, waits on its CI, its hand-over to anvil, a loop keeping
// open PRs fresh, and the strip's record of each. The Rust crate's modules, one C file each, keeping
// their answers, their writes and their error wording.
//
// Every pull request is on the home Forgejo (kb forgejo-only-github-ignored): a github.com address
// is refused, and the Rust's GitHub paths are gone with it.
//
// Every call that can fail returns a status and fills a struct pr_error, whose kind tells apart the
// failures a caller acts on (the Rust's Kind). What a call fills is the caller's: a struct buf it
// appends to is one the caller has initialised.
#ifndef PR_H
#define PR_H

#include "base.h"
#include "forgejo.h"
#include "logline.h"
#include "sproto.h"

// --- Errors -------------------------------------------------------------------------------------

// What kind of failure an error is (the Rust's Kind).
enum pr_kind : uint8_t {
    pr_other,
    // One of forgejo-api's kinds, in pr_error's forgejo.
    pr_forgejo,
    pr_timed_out,  // "timed out"
    pr_closed,     // "closed without merge"
    pr_not_green,  // "CI did not pass"
    pr_no_ci,      // "no CI reported": a head on a repo that runs CI where no check ever reported
};

struct pr_error {
    struct error text;
    enum pr_kind kind;
    enum forgejo_kind forgejo; // for pr_forgejo
};

str pr_error_text(const struct pr_error *e);
// Whether e is forgejo-api's failure of kind k.
bool pr_error_is_forgejo(const struct pr_error *e, enum forgejo_kind k);

// --- Where output goes --------------------------------------------------------------------------

// What a command writes as it goes: stdout for a tool, a buffer in a test.
struct pr_out {
    void (*write)(void *context, str bytes);
    void *context;
};

struct pr_out pr_out_stdout(void);
struct pr_out pr_out_stderr(void);
// Appends to b.
struct pr_out pr_out_buf(struct buf *b);
[[gnu::format(printf, 2, 3)]] void pr_say(struct pr_out o, const char *format, ...);

// --- A pull request -----------------------------------------------------------------------------

// A pull request on the home Forgejo: its repo ("owner/name") and number.
struct pr_ref {
    struct buf repo;
    int64_t number;
};

void pr_ref_drop(struct pr_ref *r);
// "forgejo.romaine.life/owner/name#12", appended to out.
void pr_ref_text(const struct pr_ref *r, struct buf *out);
// Reads the PR from the front of args: `<owner/repo> <number>`,
// `forgejo.romaine.life/<owner/repo> <number>` or the PR's page. *used is how many args it took;
// r is initialised here, and left empty on failure.
STATUS enum status pr_parse_ref(const str *args, size_t count, struct pr_ref *r, size_t *used, struct pr_error *err);
// A commit's first 7 bytes, as the tools name it.
str pr_short(str sha);
// The PR's head commit, appended to out.
STATUS enum status pr_head_sha(const struct pr_ref *r, struct buf *out, struct pr_error *err);

// --- What every tool's command line shares (cli.go) ----------------------------------------------

// Reads the PR from the front of args, or prints "usage: <tool> <owner/repo> <number> | <PR URL>
// <rest>" on stderr and returns false, for the tool to end with 2; *used is how many args it took.
// The commands run inside ix.exe, so nothing here ends the process.
bool pr_args_of(str tool, str rest, const str *args, size_t count, struct pr_ref *r, size_t *used);
// What a tool ends with: 1 with "<tool>: <err>" on stderr when err is given, else 0.
int pr_exit_code(str tool, const struct pr_error *err);

// --- Where the few log lines go (log.go) --------------------------------------------------------


// Points the log lines at log (strip-owner's), nullptr for stderr again.
void pr_set_log(struct logline_logger *log);

// --- Runs strip-owner already knows of (known.go) -----------------------------------------------

// Answers the run numbered number in repo from the events strip-owner has applied, filling *out (a
// record owning nothing yet) and returning true, so a read of a PR inside strip-owner asks Forgejo
// only about a run no event has told of whole. Unset in any other process, which asks Forgejo.
typedef bool pr_known_run_fn(void *context, str repo, int64_t number, struct forgejo_run *out);
void pr_set_known_run(pr_known_run_fn *f, void *context);

// --- The hold (hold.go) ---------------------------------------------------------------------------

// A hold on the session's window, or none.
struct pr_release {
    bool held;
    struct sproto_release release;
};
// Holds the session's window while the caller waits, labelled label: strip-owner keeps it from
// waking, and its tab shows label. None outside a session or a pane, or when strip-owner can't be
// reached. Ctrl-C lets it go and ends the process with 130.
void pr_hold(str label, struct pr_release *out);
// Lets the hold go; once, and nothing for none.
void pr_release(struct pr_release *r);

// --- The strip's record (note.go) -------------------------------------------------------------------

// The agent a note says it came from: "claude".
#define PR_AGENT "claude"
// This session, appended: CLAUDE_CODE_SESSION_ID, or nothing.
void pr_current_session(struct buf *out);
// Tells strip-owner the strip changed.
STATUS enum status pr_changed(struct pr_error *err);

// --- The work package a PR links (ticket.go) ---------------------------------------------------------

// Why a PR with this description can't be handed over for want of a work package, appended to
// out: it links none, or one OpenProject doesn't have. Nothing when it links a real one.
void pr_ticket_problem(str body, struct buf *out);
// The work packages body links, in order, each once, appended to out (forgejo_list_drop with
// decl_string).
void pr_ticket_ids(str body, struct forgejo_strings *out);
// Answers why wp isn't a work package (appended to out; nothing when it is), in place of
// OpenProject: for tests. nullptr asks OpenProject again.
typedef void pr_ticket_look_up_fn(str wp, struct buf *out);
void pr_set_ticket_look_up(pr_ticket_look_up_fn *f);

// --- One fixed read, and waiting on CI (status.go, watch.go) ---------------------------------------

// Prints one fixed read of the PR, in order: header, every check on the head, the failures' log
// lines, anvil's word, the set, reviews and comments, and the ready block; and records the state
// it decided for the strip. local_dir, when given, is a checkout whose unpushed commits the ready
// block counts.
STATUS enum status pr_status(const struct pr_ref *r, str local_dir, struct pr_out w, struct pr_error *err);
// Polls the PR's head until its checks settle (at most timeout_ms), then reads it as pr_status
// does: pr_not_green when a check failed or is pending, pr_no_ci when none reported on a repo that
// runs CI.
STATUS enum status pr_watch(const struct pr_ref *r, str local_dir, uint64_t timeout_ms, struct pr_out w,
                            struct pr_error *err);
// The longest pause between polls while nothing runs (30 s); settable so tests needn't wait.
void pr_set_poll_every_ms(uint64_t ms);

// --- Handing a PR over (ready.go, land.go) -----------------------------------------------------------

// pull-request ready's switches.
struct pr_ready_options {
    str local_dir;
    bool auto_merge;
    bool dry_run;
};
// Hands a PR over: refuses a checkout with unpushed commits; a PR into the default branch with
// auto_merge goes to anvil; otherwise updates the branch when behind, waits for the head's checks,
// refuses an unverified head, drops a WIP prefix and, with auto_merge, lands it. dry_run does the
// reads and prints the writes it would make.
STATUS enum status pr_ready(const struct pr_ref *r, const struct pr_ready_options *opt, struct pr_out w,
                            struct pr_error *err);
// How many tries a branch update is given to move the head, and how far apart (30, 3 s).
void pr_set_move_pace(unsigned tries, uint64_t every_ms);
// How many tries a merge Forgejo answers "try later" is given, and how far apart (10, 3 s).
void pr_set_land_pace(unsigned tries, uint64_t every_ms);

// What a session reads once its PR is handed over, and what strip-owner give says of it.
extern const char pr_handed_off[];
extern const char pr_given_landing[];
// Gives a PR over to land: anvil's label on it, the strip's land record, the session's window
// held; then says pr_handed_off to w where there is a session. A draft or stacked PR is refused.
STATUS enum status pr_hand(const struct pr_ref *r, struct pr_out w, struct pr_error *err);
// pr_hand saying nothing, for a caller that says it after its own words.
STATUS enum status pr_hand_over(const struct pr_ref *r, struct pr_error *err);
// Says pr_handed_off to w where there is a session.
void pr_say_handed_off(struct pr_out w);
// Makes this session the owner of a PR it opened and left open.
STATUS enum status pr_own(const struct pr_ref *r, struct pr_error *err);
// Hands this session's PR to session to, or with to "" frees it.
STATUS enum status pr_give(const struct pr_ref *r, str to, struct pr_error *err);
// Squash-merges head, deleting the branch, retrying while Forgejo says to try later; force
// merges past failing checks.
STATUS enum status pr_land(struct forgejo_client *c, const struct pr_ref *r, str head, struct pr_error *err);
STATUS enum status pr_force_land(struct forgejo_client *c, const struct pr_ref *r, str head, struct pr_error *err);

// How anvil words a set member's stop when the set's test failed.
#define PR_SET_TEST_FAILED "CI failed: anvil / group"
// Whether a stop is the set's test failing, in anvil's words or merge-queue's.
bool pr_set_test_failed(str description);
// What anvil says stopped a PR, as a notice in strip-owner's words, the head it was found on, and
// when it is the set's test, every member of the set, the root first (set_count 0 otherwise).
// Empty while it is in line, landed or closed. pr_stop_drop gives it back.
struct pr_stop {
    struct buf problem;
    struct buf head;
    struct pr_ref *set;
    size_t set_count;
};
void pr_stop_drop(struct pr_stop *s);
STATUS enum status pr_queue_stop(struct forgejo_client *c, const struct pr_ref *r, struct pr_stop *out,
                                 struct pr_error *err);
// pr_queue_stop's problem and head, appended.
STATUS enum status pr_queue_problem(struct forgejo_client *c, const struct pr_ref *r, struct buf *problem,
                                    struct buf *head, struct pr_error *err);
// The stop of a set whose test failed, the same whichever member it is read from.
void pr_set_stop(const struct forgejo_set *set, const struct forgejo_status *stopped, struct pr_stop *out);

// --- Fresh (fresh.go) ----------------------------------------------------------------------------------

// What a failed read says about the PR.
enum pr_failure : uint8_t {
    pr_failure_unread,      // a read that failed while the host answers; read again later
    pr_failure_gone,        // a PR that no longer exists
    pr_failure_unreachable, // Forgejo not answering
};
// What err, from reading r, means: a not-found is the PR gone only when Forgejo answers and a
// second read of the PR misses too.
enum pr_failure pr_diagnose(const struct pr_ref *r, const struct pr_error *err);
enum pr_failure pr_confirm_gone(struct forgejo_client *c, const struct pr_ref *r);
// Reads a PR again for the strip; with update it also updates a branch behind the default branch
// and flags one that conflicts, saying so on stderr.
STATUS enum status pr_refresh(const struct pr_ref *r, bool update, struct pr_error *err);

// --- A commit handed over (commit.go) ----------------------------------------------------------------

// Gives repo's commit sha over to strip-owner to follow to delivered.
STATUS enum status pr_hand_commit(str repo, str sha, struct pr_error *err);
// Reads a commit handed over again for the strip.
STATUS enum status pr_refresh_commit(const struct sproto_note *n, struct pr_error *err);
// A commit's record, into *out (decl_drop with sproto_note_decl, failed or not).
STATUS enum status pr_read_commit(struct forgejo_client *c, str repo, str sha, struct sproto_note *out,
                                  struct pr_error *err);
// Reads a commit handed over from its page, the first argument, into *out (a note naming it, with
// no number; decl_drop it); false when it isn't one.
bool pr_parse_commit(const str *args, size_t count, struct sproto_note *out);

// --- Forgejo's CI load (ciload.go) ---------------------------------------------------------------------

// The runners read, as a list of sproto_ci_runner (forgejo_list_drop with sproto_ci_runner_decl).
struct pr_ci_runners {
    struct allocator *a;
    struct sproto_ci_runner *items;
    size_t len;
    size_t cap;
};
// Reads every job waiting and running in each organization and the PRs in anvil's line into *out
// (a new load made from held at now). On a failure *out is left empty and held is the caller's
// answer, as Go's is.
STATUS enum status pr_read_ci_load(struct forgejo_client *c, const struct sproto_ci_load *held, int64_t now,
                                   struct sproto_ci_load *out, struct pr_error *err);
// Reads one PR to say whether it is in anvil's line (*queued), its record into *q (decl_drop with
// sproto_queued_pr_decl): filled beside a failure to read its place, as Go's is.
STATUS enum status pr_read_queued(struct forgejo_client *c, str repo, int64_t number, int64_t known,
                                  struct sproto_queued_pr *q, bool *queued, struct pr_error *err);
// Appends the runners each organization can use, each once.
STATUS enum status pr_read_runners(struct forgejo_client *c, struct pr_ci_runners *out, struct pr_error *err);
// The owner/name a job's page is under, appended; nothing where Go's url.Parse fails.
void pr_job_repo(str page, struct buf *out);

// --- A PR's runs: logs, times, rerun, runners, the queue (logs.go and the rest) ---------------------

// What pull-request logs and its kin read: a pull request's runs, or one run or job by its page.
struct pr_log_target {
    struct pr_ref pr;
    struct buf repo;
    int64_t run; // 0 for a pull request's
    int64_t job; // the job's place in its run, -1 for none
};
void pr_log_target_drop(struct pr_log_target *t);
// Reads a run or job URL or a pull request from the front of args (*used is how many it took). A
// bare owner/repo is on the home Forgejo; one on GitHub is refused. t is initialised here.
STATUS enum status pr_parse_log_target(const str *args, size_t count, struct pr_log_target *t, size_t *used,
                                       struct pr_error *err);
// pull-request logs' switches; step is -1 for a job's whole log.
struct pr_log_options {
    str job;
    int64_t step;
    // One run of each job, 1 being its first; 0 is its latest.
    int64_t attempt;
    bool follow;
    uint64_t timeout_ms;
};
// Prints the target's jobs' logs, or with follow, prints them as they grow until the jobs end.
STATUS enum status pr_logs(const struct pr_log_target *t, const struct pr_log_options *opt, struct pr_out w,
                           struct pr_error *err);
// How often a follow asks for more (2 s); settable so tests needn't wait.
void pr_set_follow_every_ms(uint64_t ms);
// Prints where the target's runs spent their time; job, when given, narrows each run to it.
STATUS enum status pr_times(const struct pr_log_target *t, str job, struct pr_out w, struct pr_error *err);
// Reruns the job the target or job names, or else each failed job no failed job comes before.
STATUS enum status pr_rerun(const struct pr_log_target *t, str job, struct pr_out w, struct pr_error *err);
// Prints why the target's waiting jobs wait, or with t nullptr, every runner and what it does.
STATUS enum status pr_runners(const struct pr_log_target *t, str job, struct pr_out w, struct pr_error *err);
// Prints the jobs waiting for a runner on the home Forgejo, whose and how long each has waited.
STATUS enum status pr_ci_queue(struct pr_out w, struct pr_error *err);

#endif
