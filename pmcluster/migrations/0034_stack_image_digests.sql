-- 0034_stack_image_digests.sql — per-stack image digest lockfile.
--
-- A rendered image is pinned to the digest resolved for its tag
-- (repo:tag@sha256:<digest>). The resolved digest is stored per stack/service
-- so an unchanged image reference reuses it on the next deploy: an upstream
-- re-push of the same tag (e.g. postgis:16-3.4) cannot silently roll a live
-- stateful service. A changed tag/reference re-resolves and replaces the row.

CREATE TABLE stack_image_digests (
    stack_name  TEXT    NOT NULL,
    service     TEXT    NOT NULL,
    image_ref   TEXT    NOT NULL,
    digest      TEXT    NOT NULL,
    resolved_at INTEGER NOT NULL,
    PRIMARY KEY (stack_name, service),
    FOREIGN KEY (stack_name) REFERENCES stacks(name) ON DELETE CASCADE
) STRICT;
