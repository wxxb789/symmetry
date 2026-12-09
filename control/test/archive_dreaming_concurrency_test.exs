defmodule SymmetryControl.ArchiveDreamingConcurrencyTest do
  @moduledoc """
  Proves Dream commit and quarantine serialize on the real PostgreSQL 18 row
  locks: `FOR SHARE` over every consumed input versus quarantine's `FOR UPDATE`.
  """

  use ExUnit.Case, async: false

  import Ecto.Query
  import SymmetryControl.ArchiveFixtures

  alias Ecto.Adapters.SQL.Sandbox
  alias SymmetryControl.Archive.Dreaming
  alias SymmetryControl.Archive.Dreaming.Commit
  alias SymmetryControl.Archive.MemoryCitation
  alias SymmetryControl.Archive.MemoryRevision
  alias SymmetryControl.Archive.Quarantine
  alias SymmetryControl.Repo

  setup do
    :ok = Sandbox.checkout(Repo, sandbox: false)

    previous = Application.get_env(:symmetry_control, :dreaming)

    Application.put_env(
      :symmetry_control,
      :dreaming,
      Keyword.merge(previous || [],
        min_sessions: 1,
        daily_budget_microusd: 10_000_000,
        attempt_budget_microusd: 100_000,
        lease_seconds: 120,
        max_input_bytes: 192 * 1024
      )
    )

    user = SymmetryControl.AuthFixtures.user()
    {instance, token} = SymmetryControl.AuthFixtures.instance(user)
    team = SymmetryControl.Accounts.ensure_team!()
    project = project(team)
    repository = repository(project, "org/concurrency-#{System.unique_integer([:positive])}")
    {:ok, credential} = SymmetryControl.Accounts.authenticate_instance(token)

    on_exit(fn ->
      :ok = Sandbox.checkout(Repo, sandbox: false)
      cleanup(project.id)
      Sandbox.checkin(Repo)

      if previous do
        Application.put_env(:symmetry_control, :dreaming, previous)
      else
        Application.delete_env(:symmetry_control, :dreaming)
      end
    end)

    %{
      user: user,
      instance: instance,
      token: token,
      project: project,
      repository: repository,
      credential: credential
    }
  end

  test "quarantine holding FOR UPDATE blocks a Dream commit; the commit aborts", ctx do
    claim = seed_claim(ctx)
    [input] = claim.turns
    proposal = proposal(claim, "quarantine-wins", input["content_text"])

    attach_blocker([:symmetry_control, :archive, :quarantine, :locked], [input["turn_id"]])

    quarantine_task =
      Task.async(fn ->
        :ok = Sandbox.checkout(Repo, sandbox: false)

        try do
          Quarantine.quarantine(ctx.credential, %{
            "schema_version" => "symmetry.v2.archive_quarantine_request",
            "turn_ids" => [input["turn_id"]]
          })
        after
          Sandbox.checkin(Repo)
        end
      end)

    assert_receive {:locked, pid}, 2_000
    assert pid == quarantine_task.pid

    commit_task =
      Task.async(fn ->
        :ok = Sandbox.checkout(Repo, sandbox: false)

        try do
          Commit.commit(claim.claim_id, claim.attempt_id, claim.owner, proposal)
        after
          Sandbox.checkin(Repo)
        end
      end)

    assert eventually(fn -> waiting_on_lock?("FOR SHARE") end)

    send(quarantine_task.pid, {:release, self()})
    assert {:ok, _} = Task.await(quarantine_task, 10_000)
    assert {:error, :quarantined_input} = Task.await(commit_task, 10_000)

    assert Repo.aggregate(from(r in MemoryRevision, where: r.project_id == ^ctx.project.id), :count) == 0
  end

  test "Dream commit holding FOR SHARE blocks quarantine until the revision publishes", ctx do
    claim = seed_claim(ctx)
    [input] = claim.turns
    proposal = proposal(claim, "dream-wins", input["content_text"])

    attach_blocker([:symmetry_control, :archive, :dreaming, :locked], [claim.attempt_id])

    commit_task =
      Task.async(fn ->
        :ok = Sandbox.checkout(Repo, sandbox: false)

        try do
          Commit.commit(claim.claim_id, claim.attempt_id, claim.owner, proposal)
        after
          Sandbox.checkin(Repo)
        end
      end)

    assert_receive {:locked, pid}, 2_000
    assert pid == commit_task.pid

    quarantine_task =
      Task.async(fn ->
        :ok = Sandbox.checkout(Repo, sandbox: false)

        try do
          Quarantine.quarantine(ctx.credential, %{
            "schema_version" => "symmetry.v2.archive_quarantine_request",
            "turn_ids" => [input["turn_id"]]
          })
        after
          Sandbox.checkin(Repo)
        end
      end)

    assert eventually(fn -> waiting_on_lock?("FOR UPDATE") end)

    send(commit_task.pid, {:release, self()})
    assert {:ok, result} = Task.await(commit_task, 10_000)
    assert [note] = result["notes"]

    assert {:ok, _} = Task.await(quarantine_task, 10_000)

    revision = Repo.get!(MemoryRevision, note["revision_id"])
    assert revision.is_quarantined
    assert revision.title == ""
    assert revision.summary_line == ""
    assert revision.body_markdown == ""

    [citation] = Repo.all(from(c in MemoryCitation, where: c.revision_id == ^revision.id))
    assert citation.is_quarantined
    assert citation.excerpt == ""
  end

  defp seed_claim(ctx) do
    response =
      ingest!(
        ctx.token,
        body(ctx.instance, ctx.repository, [
          %{
            "native_session_id" => "lock-#{System.unique_integer([:positive])}",
            "turns" => [turn(1, "lock marker content")]
          }
        ])
      )

    [session] = response["sessions"]
    mark_terminal!(session["session_id"])
    {:ok, claim} = Dreaming.claim(ctx.project.id, owner: "worker-lock")
    claim
  end

  defp proposal(claim, slug, excerpt) do
    [turn] = claim.turns

    %{
      "notes" => [
        %{
          "slug" => slug,
          "category" => "repo_gotcha",
          "title" => "Locked note",
          "summary_line" => "serialized",
          "body_markdown" => "body",
          "citations" => [%{"turn_id" => turn["turn_id"], "excerpt" => excerpt}]
        }
      ]
    }
  end

  defp attach_blocker(event, match_values) do
    test_pid = self()
    handler = "archive-lock-#{System.unique_integer([:positive])}"

    :telemetry.attach(
      handler,
      event,
      fn _event, _measurements, metadata, _config ->
        if Enum.any?(match_values, &(&1 in MetadataValues.values(metadata))) do
          send(test_pid, {:locked, self()})

          receive do
            {:release, _pid} -> :ok
          after
            5_000 -> :ok
          end
        end
      end,
      nil
    )

    on_exit(fn -> :telemetry.detach(handler) end)
  end

  defp waiting_on_lock?(marker) do
    %{rows: [[count]]} =
      Repo.query!(
        """
        SELECT count(*) FROM pg_stat_activity
        WHERE wait_event_type = 'Lock' AND query ILIKE '%' || $1 || '%'
        """,
        [marker]
      )

    count > 0
  end

  defp eventually(fun, attempts \\ 200)
  defp eventually(fun, 0), do: fun.()

  defp eventually(fun, attempts) do
    if fun.() do
      true
    else
      Process.sleep(10)
      eventually(fun, attempts - 1)
    end
  end

  defp cleanup(project_id) do
    dump = Ecto.UUID.dump!(project_id)

    statements = [
      "DELETE FROM room_events WHERE archive_session_id IN (SELECT id FROM collected_sessions WHERE project_id = $1)",
      "DELETE FROM memory_citations WHERE revision_id IN (SELECT id FROM memory_revisions WHERE project_id = $1)",
      "DELETE FROM memory_revision_inputs WHERE revision_id IN (SELECT id FROM memory_revisions WHERE project_id = $1)",
      "DELETE FROM memory_revisions WHERE project_id = $1",
      "DELETE FROM memory_notes WHERE project_id = $1",
      "DELETE FROM dream_attempt_inputs WHERE claim_attempt_id IN (SELECT a.claim_attempt_id FROM dream_claim_attempts a JOIN dream_batch_claims c ON c.id = a.dream_batch_id WHERE c.project_id = $1)",
      "DELETE FROM dream_claim_attempts WHERE dream_batch_id IN (SELECT id FROM dream_batch_claims WHERE project_id = $1)",
      "DELETE FROM dream_batch_claims WHERE project_id = $1",
      "DELETE FROM collected_turns WHERE session_id IN (SELECT id FROM collected_sessions WHERE project_id = $1)",
      "DELETE FROM collected_sessions WHERE project_id = $1",
      "DELETE FROM repositories WHERE project_id = $1",
      "DELETE FROM projects WHERE id = $1"
    ]

    Enum.each(statements, fn statement -> Repo.query!(statement, [dump]) end)
  end
end

defmodule MetadataValues do
  @moduledoc false

  def values(metadata) do
    metadata
    |> Map.values()
    |> Enum.flat_map(fn
      value when is_list(value) -> value
      value -> [value]
    end)
  end
end
