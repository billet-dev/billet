-- migration 152: workspace_conversations
--
-- EVERY CONVERSATION A WORKSPACE HELD BEFORE ITS OWNER BEGAN ANOTHER (#1526). Its owner may start
-- its coding agent on a new conversation: the control plane chooses its id, a lower-case UUID,
-- and records it as the workspace's conversation in place of the one it held. The one it held is
-- not deleted (its transcript is in the owner's home, which billet never reads) and stays
-- resumable by a create (`billet ws new --resume`, #1037), which finds a conversation's newest
-- holder through workspaces.conversation and, from this migration, through this table: the
-- workspace that held it until its owner began another, the home it was kept in then
-- (conversation_home, empty where never proved, as the workspace's own column is), whether it
-- was a resumed one (conversation_resumed, which a put-back restores), and whether its home was
-- left unsettled then or by any stop of the workspace's since (home_unsettled, #1316), which a
-- later clean stop never erases. NO BRANCH: what the workspace's row holds is its guest's last
-- claim, read when it was asked, of no particular conversation, so a create resuming one of these
-- names its ref. A recovery that begins a conversation of its own (#1688) keeps nothing here, as
-- before.
-- ended_at is when it stopped being the workspace's, which orders it against every other holder.
--
-- HELD STILL WHILE ITS WORKSPACE IS OPEN: its guest may yet run it (a start the guest never carried
-- out, a session not yet ended), so a create resumes it only once that workspace is removed, as it
-- resumes any conversation once the workspace that held it is (migration 109's rule).
--
-- BOUND TO ITS WORKSPACE'S ROW: a row here is kept for as long as the workspace's row is, and goes
-- with it. A workspace's row is never removed today, so neither is its row here; anything that
-- comes to remove one removes these with it. One row a conversation a workspace held, keyed by
-- both, so a put-back of a new conversation whose start was refused removes the one it wrote.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE workspace_conversations (
    workspace_id TEXT NOT NULL,
    owner_id INTEGER NOT NULL CHECK (owner_id > 0),
    conversation TEXT NOT NULL CHECK (length(conversation) = 36),
    conversation_home TEXT NOT NULL,
    home_unsettled TEXT NOT NULL,
    conversation_resumed INTEGER NOT NULL CHECK (conversation_resumed IN (0, 1)),
    ended_at TEXT NOT NULL,
    PRIMARY KEY (workspace_id, conversation)
) STRICT
-- +billet:end

-- +billet:statement
CREATE INDEX workspace_conversations_owner_idx ON workspace_conversations(owner_id, conversation)
-- +billet:end
