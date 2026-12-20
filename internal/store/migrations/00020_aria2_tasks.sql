-- +goose Up
-- 旧客户端不得沿用历史凭据访问新的 RPC 接口，保留行版本防止旧表单撤销新密钥。
UPDATE qbt_api_key SET active = 0, key_secret = '', row_version = row_version + 1 WHERE active = 1;
DELETE FROM sessions WHERE audience = 'qbt';

CREATE TABLE aria2_tasks (
    hash TEXT NOT NULL PRIMARY KEY REFERENCES downloads(hash) ON DELETE CASCADE,
    gid TEXT NOT NULL UNIQUE CHECK (length(gid) = 16 AND gid NOT GLOB '*[^0-9a-f]*' AND gid != '0000000000000000'),
    legacy INTEGER NOT NULL CHECK (legacy IN (0, 1)),
    dir TEXT NOT NULL DEFAULT ''
);

INSERT INTO aria2_tasks (hash, gid, legacy)
SELECT hash, lower(hex(randomblob(8))), state IN ('COMPLETED', 'FAILED')
FROM downloads;

-- +goose StatementBegin
CREATE TRIGGER aria2_task_on_insert
AFTER INSERT ON downloads
BEGIN
    INSERT INTO aria2_tasks (hash, gid, legacy) VALUES (NEW.hash, lower(hex(randomblob(8))), 0);
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER aria2_task_on_revive
AFTER UPDATE OF state ON downloads
WHEN OLD.state = 'DELETED' AND NEW.state != 'DELETED'
BEGIN
    INSERT INTO aria2_tasks (hash, gid, legacy) VALUES (NEW.hash, lower(hex(randomblob(8))), 0)
    ON CONFLICT(hash) DO UPDATE SET gid = NULLIF(excluded.gid, aria2_tasks.gid), legacy = 0, dir = '';
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER aria2_task_on_resume
AFTER UPDATE OF state ON downloads
WHEN OLD.state IN ('COMPLETED', 'FAILED')
 AND NEW.state NOT IN ('COMPLETED', 'FAILED', 'CANCELLED', 'DELETE_REQUESTED', 'DELETED')
BEGIN
    UPDATE aria2_tasks SET legacy = 0 WHERE hash = NEW.hash AND legacy = 1;
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER aria2_task_on_resume;
DROP TRIGGER aria2_task_on_revive;
DROP TRIGGER aria2_task_on_insert;
DROP TABLE aria2_tasks;
