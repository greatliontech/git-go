# Confined Filesystem Tree and Atomic File Primitives

This document specifies the confined filesystem tree primitive (in both
operating-system and in-memory realizations) and the cross-cutting lockfile and
atomic file publication primitives.

## Confinement and path admission

A tree path is a slash-separated relative path within a confined tree. The
empty string `""` denotes the tree root where root operations (entry metadata
inspection, directory listing, and recursive directory creation) allow it.
Every non-root path consists of one or more non-empty components separated by
single `'/'` bytes, with no leading or trailing `'/'`, no `"."` or `".."`
components, and no NUL (`\x00`) bytes.

**REQ-filesystem-confined** (invariant): Path validation and both operating-system and
in-memory confined trees MUST reject any path that is empty (when root is
disallowed), starts or ends with `'/'`, contains empty components (`"//"`),
contains `"."` or `".."`, or contains `\x00`, failing as outside-root without
accessing the underlying storage.

**REQ-filesystem-no-escape** (behavior): When resolving leading directory components on
read operations (metadata inspection, opening or reading a file, reading a
symbolic link target, or listing a directory), operating-system and in-memory
confined trees MUST follow leading symbolic links whose targets remain within
the tree root (up to 40 symlink hops) while failing as outside-root if any
leading symbolic link resolves to an absolute path, contains `\x00`, or
traverses `".."` above the tree root.

**REQ-filesystem-final-link** (behavior): Operations on a tree path whose final
component names a symbolic link MUST act on the symbolic link entry itself:
metadata inspection reports symbolic-link kind, reading the link returns its
target string, atomic file publication and replacing symbolic-link creation
replace the link entry, removal unlinks the link entry, and opening or reading
file content, listing a directory, and updating modification time fail as
no-entry.

**REQ-filesystem-no-write-through-link** (invariant): Mutating tree operations
(create-only file addition, atomic file publication, symbolic-link creation,
recursive directory creation, entry removal, and modification-time updates)
MUST NOT traverse any leading symbolic link component (even one pointing inside
the tree root), failing as outside-root.

**REQ-filesystem-boundary-confinement** (invariant): Host-path boundary confinement
and root-confined symbolic-link resolution MUST admit cleaned non-empty
candidate paths that equal or lie strictly beneath a cleaned non-empty boundary
root (including filesystem roots such as `"/"` without double-separator
mismatches while rejecting sibling paths that share only a string prefix) and
resolve symbolic-link components step by step up to 40 hops while verifying
that every intermediate target remains within an allowed boundary root.

## Tree inspection and mutation

**REQ-filesystem-read** (behavior): Opening or reading a regular file MUST return the
byte content at the given tree path, failing as no-entry when the path does not
exist or names a directory, symbolic link, or non-regular file.

**REQ-filesystem-list** (behavior): Listing a directory MUST return the direct children
of the directory at the given tree path (or the tree root when the path is
empty) sorted in ascending byte order of entry name, failing as no-entry when
the target does not exist or is not a directory.

**REQ-filesystem-create-only** (behavior): Create-only file addition and non-replacing
symbolic-link creation MUST create the target entry only when no entry occupies
the target path, failing as entry-exists without modifying the existing entry
if the path is already occupied.

**REQ-filesystem-create-parents** (behavior): Recursive directory creation and file
addition or atomic file publication with parent creation enabled MUST create
any missing ancestor directories inside the tree root, failing as no-entry if
an ancestor component is occupied by a regular file and as outside-root if
occupied by a symbolic link (or as entry-exists when the final component of
recursive directory creation is a non-directory).

**REQ-filesystem-remove-moment** (behavior): Removing an entry MUST unlink a regular
file, symbolic link, or empty directory at the target path without following
symbolic links, failing as no-entry if the entry is absent and as entry-exists
if the entry is a non-empty directory.

**REQ-filesystem-durable** (behavior): On an operating-system confined tree, mutating
operations (file addition, atomic file publication, symbolic-link creation,
recursive directory creation, entry removal, and modification-time updates)
MUST flush newly written file content and metadata and the containing parent
directory to durable storage before reporting success.

**REQ-filesystem-timestamp-read** (behavior): Entry metadata inspection and directory
listing MUST populate the reported modification time and modification-time
presence flag from the entry's stored modification time.

**REQ-filesystem-timestamp-set** (behavior): Updating modification time MUST update the
modification time of a regular file (including read-only `0444` files) without
following symbolic links and return the resulting timestamp, failing as
no-entry if the target is missing or not a regular file.

**REQ-filesystem-timestamp-initial** (behavior): When an explicit initial modification
time is supplied for a staged file or lockfile, the staging file's modification
time MUST be set before the file is linked or renamed into place so concurrent
readers never observe a default creation timestamp at the published path.

**REQ-filesystem-read-only-mark** (behavior): When read-only publication is requested,
the published regular file MUST have write permission bits cleared (`0444`
adjusted by shared-repository permissions) before publication, while still
allowing subsequent atomic replacement, removal, and modification-time updates
on that path.

## Atomic addition, publication by rename, and lockfiles

**REQ-filesystem-add-atomic** (invariant, refines REQ-operations-guarantee-named): Create-only
file addition (and conditional staging-file publication when absent) MUST write
the complete payload to a sibling temporary file in the target's parent
directory, apply permissions (restricting mode bits to the file owner when
owner-only publication is requested, regardless of shared-repository permission
settings) and any initial modification time, flush the
temporary file to durable storage, atomically link it to the target path
without overwriting existing entries, unlink the temporary sibling, and flush
the parent directory to durable storage (unless post-publication directory
synchronization is explicitly deferred on a staging file).

**REQ-filesystem-cleanup-owned** (invariant): Whenever a lockfile or confined tree
operation rolls back or cleans up a staging or `.lock` file, it MUST verify
that the directory entry still refers to the same underlying file identity
(device and inode) created by the operation, leaving any competing replacement
file at that path untouched.

**REQ-filesystem-cleanup-failure** (behavior): If unlinking an owned staging or `.lock`
file fails for any reason other than the entry already being absent, the
operation MUST report a storage-failure error carrying the cleanup failure (and
the prior failure cause when cleanup was triggered by an earlier failure or
cancellation).

**REQ-filesystem-publish-bytes** (behavior, refines REQ-operations-guarantee-named): Atomic
file publication and lockfile commit MUST write the complete payload to a
sibling temporary or `.lock` file, finalize shared-repository permissions (or
owner-only permissions when requested, stripping group and other permission bits
regardless of shared-repository settings) and
any optional initial modification time without following symbolic links, verify
the staging inode fence (failing as broken-fence on mismatch), and flush the
file to durable storage before renaming it over the target path.

**REQ-filesystem-publish-rename** (invariant): Replacing a regular file or symbolic link
via atomic file publication or lockfile commit MUST use an atomic
same-directory rename so concurrent readers observe either the previous entry
or the complete replacement file, failing as entry-exists on a confined tree
when the target path is occupied by a directory.

**REQ-filesystem-publish-durable** (behavior): After linking or renaming a staging or
`.lock` file into place, operating-system confined trees and lockfile or
staging-file publication MUST flush the containing parent directory to durable
storage before reporting success unless post-publication directory
synchronization is explicitly deferred on a lockfile or staging file (with file
content, metadata, and inode-fence durability completed before the rename or
link step).

**REQ-filesystem-publish-abandon** (invariant, refines REQ-operations-cancel-before): If
writing, permission or timestamp finalization, file durability sync,
inode-fence verification, or pre-rename cancellation checks fail before the
rename or link step, the operation MUST leave the target entry untouched and
unlink its owned staging or `.lock` file under REQ-filesystem-cleanup-owned.

**REQ-filesystem-publish-unknown** (behavior): If the rename or link step fails with an
uncertain completion state or the post-publication directory durability sync
(or modification-time inode durability sync) fails, the operation MUST report
an outcome-unknown error without unlinking the published target.

**REQ-filesystem-publish-late-cancel** (behavior, refines REQ-operations-cancel-after):
Cancellation observed after the rename or link step has succeeded MUST still
execute any un-deferred parent directory durability sync and report success
when publication finishes cleanly (or an outcome-unknown error if that sync
fails), subject to REQ-filesystem-cleanup-failure if temporary link cleanup
fails.

**REQ-filesystem-lock-create** (invariant, refines REQ-operations-cross-process): Lockfile
acquisition (standard `.lock`, process-scoped `<stem>~<pid>.lock`, and PID
lockfiles) MUST create the lock path exclusively without following symbolic
links.

**REQ-filesystem-lock-wait** (behavior): When lock creation encounters an existing entry
at the lock path, lock acquisition MUST fail immediately as lock-held when the
wait bound is zero and retry with bounded backoff when the wait bound is
positive until the lock is acquired, cancellation is signalled (failing as
cancelled), or the wait bound elapses (failing as lock-held).

**REQ-filesystem-lock-done** (invariant, refines REQ-operations-nothing-outlives): Committing,
rolling back, or closing an acquired lockfile MUST close the underlying file
descriptor and either rename the owned `.lock` file to its target or unlink it
under REQ-filesystem-cleanup-owned, reporting any unlink error under
REQ-filesystem-cleanup-failure.

**REQ-filesystem-lock-leftovers** (invariant): Contended standard `.lock` acquisitions
MUST leave existing `.lock` files in place, and PID lockfile acquisition or
absence waiting removes or supersedes an existing PID lockfile only while
holding the coordinating `<pidPath>.lock` when stale-local-PID checking proves
a same-host process is no longer alive or the configured staleness age has
elapsed.

## Error categories, admission order, and concurrency

**REQ-filesystem-kinds** (behavior, refines REQ-operations-ends): The outside-root, no-entry,
and entry-exists error categories MUST be mutually distinct and distinct from
the not-found, lock-held, storage-failure, outcome-unknown, and cancelled error
categories.

**REQ-filesystem-lock-classify** (behavior, refines REQ-operations-ends): Lockfile and
atomic-publication error classification MUST resolve combined or wrapped
failures in strict precedence order — outcome-unknown ahead of lock-held ahead
of storage-failure (including cancellation accompanied by cleanup failure)
ahead of pure cancellation — while preserving underlying operating-system and
caller error chains free of internal lockfile or inode-fence sentinels.

**REQ-filesystem-path-first** (behavior): Every confined tree operation MUST validate
its path argument under REQ-filesystem-confined before checking cancellation or
accessing storage, failing as outside-root even when the cancellation signal is
already raised.

**REQ-filesystem-cancel** (behavior, refines REQ-operations-cancel-before): Given a valid tree
path, any confined tree or lockfile operation invoked with an already raised
cancellation signal MUST fail as cancelled before mutating storage.

**REQ-filesystem-concurrent** (invariant): Operating-system and in-memory confined trees
MUST be safe for concurrent use across concurrent callers without data races or
shared directory-offset corruption across concurrent directory listings.
