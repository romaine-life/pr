// A ready PR's local checkout (ready.go's checkLocal, status.go's local line), through libgit2
// rather than a git process (kb c-world-strangers-enforced).
#include "internal.h"

#include <libgit2_world.h>

// s with a zero after it, for libgit2.
static void pr_git_text(struct buf *b, str s) {
    buf_init(b, alloc_heap());
    buf_put(b, s);
    buf_put_byte(b, '\0');
}

// The repository dir is in, into *repo; failed with libgit2's words in why.
STATUS static enum status pr_git_open(str dir, git_repository **repo, struct buf *why) {
    libgit2_world_start();
    struct buf path;
    pr_git_text(&path, dir);
    enum status s = status_ok;
    if (git_repository_open_ext(repo, path.ptr, 0, nullptr) != 0) {
        buf_put(why, libgit2_world_last_error());
        s = status_failed;
    }
    buf_drop(&path);
    return s;
}

enum status pr_git_ahead(str dir, str head, int64_t *ahead, struct buf *why) {
    git_repository *repo = nullptr;
    if (pr_git_open(dir, &repo, why) != status_ok) {
        return status_failed;
    }
    struct buf ref;
    buf_init(&ref, alloc_heap());
    buf_format(&ref, "refs/remotes/origin/%.*s", (int)head.len, head.ptr);
    buf_put_byte(&ref, '\0');
    git_oid local;
    git_oid upstream;
    size_t a = 0;
    size_t b = 0;
    enum status s = status_ok;
    if (git_reference_name_to_id(&upstream, repo, ref.ptr) != 0 || git_reference_name_to_id(&local, repo, "HEAD") != 0 ||
        git_graph_ahead_behind(&a, &b, repo, &local, &upstream) != 0) {
        buf_put(why, libgit2_world_last_error());
        s = status_failed;
    }
    *ahead = (int64_t)a;
    buf_drop(&ref);
    git_repository_free(repo);
    return s;
}

enum status pr_git_fetch(str dir, str head, struct buf *why) {
    git_repository *repo = nullptr;
    if (pr_git_open(dir, &repo, why) != status_ok) {
        return status_failed;
    }
    git_remote *remote = nullptr;
    enum status s = status_ok;
    if (git_remote_lookup(&remote, repo, "origin") != 0) {
        buf_put(why, libgit2_world_last_error());
        s = status_failed;
    } else {
        struct buf spec;
        buf_init(&spec, alloc_heap());
        buf_format(&spec, "+refs/heads/%.*s:refs/remotes/origin/%.*s", (int)head.len, head.ptr, (int)head.len,
                   head.ptr);
        buf_put_byte(&spec, '\0');
        char *specs[] = {spec.ptr};
        git_strarray refspecs = {specs, 1};
        git_fetch_options opts;
        git_fetch_options_init(&opts, GIT_FETCH_OPTIONS_VERSION);
        opts.callbacks.credentials = libgit2_world_credentials;
        if (git_remote_fetch(remote, &refspecs, &opts, nullptr) != 0) {
            buf_put(why, libgit2_world_last_error());
            s = status_failed;
        }
        buf_drop(&spec);
        git_remote_free(remote);
    }
    git_repository_free(repo);
    return s;
}
