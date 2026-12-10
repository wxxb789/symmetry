defmodule SymmetryControl.Repo.Migrations.ArchiveRecallDreaming do
  @moduledoc """
  Goal 0014B: archive ingest, recall MCP, quarantine, retention, and Team
  Dreaming lookup indexes on top of the v2 baseline.

  The baseline already owns the archive tables and most semantic checks. This
  migration adds the wire-derived payload bounds that keep a decompressed batch
  from bloating JSONB/WAL, plus the indexes that keep bounded FTS, quarantine
  lineage redaction, and per-turn Dream markers off sequential scans.
  """

  use Ecto.Migration

  def change do
    create constraint(:collected_turns, :collected_turns_files_check,
             check:
               "array_length(files_touched, 1) IS NULL OR array_length(files_touched, 1) <= 128"
           )

    create constraint(:collected_turns, :collected_turns_files_text_check,
             check: "octet_length(files_touched_text) <= 4096"
           )

    create constraint(:collected_turns, :collected_turns_content_check,
             check: "octet_length(content_text) <= 32768 AND octet_length(content_sha256) = 32"
           )

    create constraint(:collected_turns, :collected_turns_payload_check,
             check:
               "structured_payload IS NULL OR octet_length(structured_payload::text) <= 16384"
           )

    create index(:collected_sessions, [:project_id, :last_activity_at])
    create index(:collected_sessions, [:repository_id, :last_activity_at])
    create index(:collected_turns, [:session_id, :turn_seq])

    create index(:collected_turns, [:dream_committed_at],
             where: "dream_committed_at IS NULL AND NOT is_quarantined AND NOT is_imported_seed",
             name: :collected_turns_uncommitted_idx
           )

    create index(:dream_attempt_inputs, [:turn_id])
    create index(:memory_citations, [:turn_id])
    create index(:memory_revisions, [:project_id, :is_quarantined])
    create index(:memory_notes, [:project_id, :state])
  end
end
