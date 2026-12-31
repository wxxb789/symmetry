defmodule SymmetryControl.Workrooms.NoReplyEvidenceTest do
  @moduledoc "Which worktree evidence lets a turn end silently, and what is shown when it cannot."
  use SymmetryControl.DataCase

  @head String.duplicate("a", 40)
  @sha String.duplicate("1", 64)
  @other String.duplicate("2", 64)
  @clean %{
    before_head: @head,
    after_head: @head,
    before_status_sha256: @sha,
    after_status_sha256: @sha,
    before_content_sha256: @sha,
    after_content_sha256: @sha,
    mutating_tools: []
  }
  @observed %{mutation_evidence_status: "observed"}
  @failure "Turn process exited with error: exit status 1"

  # {name, access, reply attrs, expected}
  # `:silent` | `:message` | {notice, evidence_verified, body fragment}
  @writer_receipt "writer_no_reply_mutation_receipt"
  @unverified "readonly_no_reply_unverified_evidence"

  @cases [
    {"writer with proven clean evidence", :writer, @clean, :silent},
    {"readonly with observed status", :readonly, @observed, :silent},
    {"writer without any evidence", :writer, %{}, {@writer_receipt, false, "unverified"}},
    {"writer without a head proof", :writer, Map.delete(@clean, :after_head), {@writer_receipt, false, "unverified"}},
    {"writer without a status proof", :writer, Map.delete(@clean, :before_status_sha256),
     {@writer_receipt, false, "unverified"}},
    {"writer without a content proof", :writer, Map.delete(@clean, :after_content_sha256),
     {@writer_receipt, false, "unverified"}},
    {"writer with unobserved tools", :writer, Map.delete(@clean, :mutating_tools),
     {@writer_receipt, false, "unverified"}},
    {"writer with an unavailable marker", :writer, Map.put(@clean, :mutation_evidence_status, "unreadable"),
     {@writer_receipt, false, "unverified"}},
    {"writer that changed files", :writer, %{mutated_files: 2},
     {@writer_receipt, true, "codex modified 2 files without prose comment"}},
    {"writer that moved HEAD", :writer, %{@clean | after_head: String.duplicate("b", 40)},
     {@writer_receipt, true, "updated Git HEAD"}},
    {"writer that edited an already dirty file", :writer, %{@clean | after_content_sha256: @other},
     {@writer_receipt, true, "modified worktree file contents"}},
    {"writer that used a mutating tool", :writer, %{@clean | mutating_tools: ["edit"]},
     {@writer_receipt, true, "invoked mutating tools (edit)"}},
    {"readonly without evidence", :readonly, %{}, {@unverified, false, "without verified clean"}},
    {"readonly with unknown status", :readonly, %{mutation_evidence_status: "unknown"},
     {@unverified, false, "without verified clean"}},
    {"readonly with a detected change", :readonly, Map.put(@observed, :mutated_files, 1),
     {@unverified, false, "without verified clean"}},
    {"failed writer that changed files", :writer,
     %{body: @failure, silence_intent: true, mutated_files: 1, mutation_evidence_status: "unknown"},
     {@writer_receipt, true, "codex modified 1 file without prose comment (#{@failure})"}},
    {"failed writer with no change", :writer, Map.merge(@clean, %{body: @failure, silence_intent: true}), :message},
    {"failed readonly turn", :readonly, %{body: @failure, silence_intent: true}, :message}
  ]

  for {name, access, attrs, expected} <- @cases do
    test name do
      settle_and_assert(unquote(access), unquote(Macro.escape(attrs)), unquote(Macro.escape(expected)))
    end
  end

  defp settle_and_assert(access, attrs, expected) do
    world = World.new()
    run = run!(world, access)
    World.start_turn!(world, run, turn_id: "t1")
    head = row!("workrooms", id: world.room_id).room_seq

    assert {:ok, receipt} = World.publish(world, run, "t1", Map.get(attrs, :body, "NO_REPLY"), attrs)
    assert row!("runs", id: run.run_id).active_turn_id == nil
    assert_outcome(expected, receipt, head, attrs)
  end

  defp run!(world, :writer), do: World.run!(world)
  defp run!(world, :readonly), do: World.run!(world, agent: "consultant", access: :readonly)

  defp assert_outcome(:silent, receipt, head, _attrs) do
    assert %{silent: true, event: nil, seq: nil, room_seq: ^head} = receipt
  end

  defp assert_outcome(:message, receipt, _head, attrs) do
    assert %{silent: false, event: %{"kind" => "message", "payload" => %{"body" => body}}} = receipt
    assert body == attrs.body
  end

  defp assert_outcome({notice, verified, fragment}, receipt, head, attrs) do
    assert %{silent: false, seq: seq, event: %{"kind" => "system_notice", "payload" => payload}} = receipt
    assert seq == head + 1
    assert %{"notice" => ^notice, "evidence_verified" => ^verified} = payload
    assert payload["body"] =~ fragment
    assert payload["failure_outcome"] == Map.get(attrs, :body)
  end
end
