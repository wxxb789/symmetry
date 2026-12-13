defmodule SymmetryControl.HarnessKindMigrationTest do
  use SymmetryControl.DataCase, async: false

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Repo
  alias SymmetryControl.Repo.Migrations.CanonicalClaudeCodeHarnessKind

  @migration Path.expand(
               "../priv/repo/migrations/20261220000000_canonical_claude_code_harness_kind.exs",
               __DIR__
             )

  setup do
    user = user()
    project = project()
    {instance, _token} = instance(user)

    %{user: user, project: project, instance: instance, task: task(project, user)}
  end

  test "rewrites every stored claude harness identity exactly once", ctx do
    room =
      workroom(ctx.project, %{default_agent_profile: "claude", task_id: ctx.task, max_agent_hops: 1})

    insert_room_event(room, "claude")

    legacy =
      run(ctx.instance, ctx.user, room, %{
        target_agent_profile: "claude",
        cause_event_seq: 7
      })

    canonical =
      run(ctx.instance, ctx.user, room, %{
        target_agent_profile: "claude_code",
        cause_event_seq: 7
      })

    handoff_worktree = worktree(ctx.instance)
    insert_handoff(ctx.task, handoff_worktree, legacy.run_id, "claude")

    apply_migration()

    assert Repo.one(
             from(w in "workrooms",
               where: w.id == type(^room, :binary_id),
               select: w.default_agent_profile
             )
           ) == "claude_code"

    assert Repo.one(
             from(e in "room_events",
               where: e.workroom_id == type(^room, :binary_id) and e.seq == 1,
               select: e.author_agent_profile
             )
           ) == "claude_code"

    assert Repo.one(
             from(h in "agent_switch_handoffs",
               where: h.task_id == type(^ctx.task, :binary_id),
               select: h.to_agent_profile
             )
           ) == "claude_code"

    requests = request_rows(room)
    assert length(requests) == 2
    assert Enum.all?(requests, fn {_id, profile, _attempt} -> profile == "claude_code" end)
    assert {_id, "claude_code", 0} = Enum.find(requests, fn {id, _p, _a} -> id == canonical.request_id end)
    assert {_id, "claude_code", 1} = Enum.find(requests, fn {id, _p, _a} -> id == legacy.request_id end)

    before = request_rows(room)
    apply_migration()
    assert request_rows(room) == before

    assert Repo.one(
             from(w in "workrooms",
               where: w.id == type(^room, :binary_id),
               select: w.default_agent_profile
             )
           ) == "claude_code"
  end

  test "reserves reconcile attempts across both aliases", ctx do
    room = workroom(ctx.project, %{task_id: ctx.task, max_agent_hops: 1})
    cause_event_seq = 41

    canonical = insert_request(room, "claude_code", 0, cause_event_seq)
    legacy_first = insert_request(room, "claude", 0, cause_event_seq)
    legacy_second = insert_request(room, "claude", 1, cause_event_seq)

    apply_migration()

    attempts =
      room
      |> request_rows()
      |> Map.new(fn {id, profile, attempt} -> {id, {profile, attempt}} end)

    assert map_size(attempts) == 3
    assert Map.fetch!(attempts, canonical) == {"claude_code", 0}
    assert {_profile, first} = Map.fetch!(attempts, legacy_first)
    assert {_profile, second} = Map.fetch!(attempts, legacy_second)
    assert Enum.sort([0, first, second]) == [0, 1, 2]

    before = request_rows(room)
    apply_migration()
    assert request_rows(room) == before
  end

  test "merges archived turns into the canonical session before dropping the alias", ctx do
    room = workroom(ctx.project, %{task_id: ctx.task, max_agent_hops: 1})
    native_session_id = "native-session-merge"
    legacy = insert_session(ctx, "claude", native_session_id)
    canonical = insert_session(ctx, "claude_code", native_session_id)

    canonical_first = insert_turn(canonical, 1, "shared")
    canonical_third = insert_turn(canonical, 3, "canonical only")
    legacy_duplicate = insert_turn(legacy, 1, "shared")
    legacy_second = insert_turn(legacy, 2, "legacy only")

    insert_room_event(room, "codex")
    insert_archived_event(room, 2, legacy, legacy_second, 2)
    revision = insert_memory_revision(ctx)
    insert_revision_input(revision, canonical_first)
    insert_revision_input(revision, legacy_duplicate)
    insert_citation(revision, legacy, legacy_second, 2)

    apply_migration()

    assert Repo.all(
             from(s in "collected_sessions",
               where: s.id == type(^legacy, :binary_id),
               select: s.id
             )
           ) == []

    turns =
      from(t in "collected_turns",
        where: t.session_id == type(^canonical, :binary_id),
        select: {t.id, t.turn_seq},
        order_by: t.turn_seq
      )
      |> Repo.all()
      |> Enum.map(fn {id, turn_seq} -> {Ecto.UUID.load!(id), turn_seq} end)

    assert turns == [{canonical_first, 1}, {legacy_second, 2}, {canonical_third, 3}]

    assert Repo.all(
             from(t in "collected_turns",
               where: t.id == type(^legacy_duplicate, :binary_id),
               select: t.id
             )
           ) == []

    assert Repo.one(
             from(s in "collected_sessions",
               where: s.id == type(^canonical, :binary_id),
               select: {s.turn_count, s.max_committed_turn_seq, s.harness_kind}
             )
           ) == {3, 3, "claude_code"}

    assert Repo.all(
             from(e in "room_events",
               where: e.archive_turn_id == type(^legacy_second, :binary_id),
               select: {e.archive_session_id, e.archive_turn_seq}
             )
           ) == [{Ecto.UUID.dump!(canonical), 2}]

    assert Repo.all(
             from(input in "memory_revision_inputs",
               where: input.revision_id == type(^revision, :binary_id),
               select: input.turn_id
             )
           ) == [Ecto.UUID.dump!(canonical_first)]

    assert Repo.all(
             from(citation in "memory_citations",
               where: citation.revision_id == type(^revision, :binary_id),
               select: {citation.turn_id, citation.session_id}
             )
           ) == [{Ecto.UUID.dump!(legacy_second), Ecto.UUID.dump!(canonical)}]
  end

  defp apply_migration do
    if !Code.ensure_loaded?(CanonicalClaudeCodeHarnessKind) do
      Code.compile_file(@migration)
    end

    for statement <- apply(CanonicalClaudeCodeHarnessKind, :statements, []) do
      Ecto.Adapters.SQL.query!(Repo, statement, [])
    end
  end

  defp insert_room_event(room, author_agent_profile) do
    Repo.insert_all("room_events", [
      %{
        workroom_id: Ecto.UUID.dump!(room),
        seq: 1,
        kind: "message",
        author_kind: "agent",
        author_agent_profile: author_agent_profile,
        payload: %{body: "legacy profile"}
      }
    ])
  end

  defp insert_handoff(task_id, worktree_id, from_run_id, to_agent_profile) do
    Repo.insert_all("agent_switch_handoffs", [
      %{
        task_id: Ecto.UUID.dump!(task_id),
        worktree_id: Ecto.UUID.dump!(worktree_id),
        switch_id: Ecto.UUID.dump!(Ecto.UUID.generate()),
        from_run_id: Ecto.UUID.dump!(from_run_id),
        to_agent_profile: to_agent_profile
      }
    ])
  end

  defp request_rows(room) do
    from(e in "execution_requests",
      where: e.workroom_id == type(^room, :binary_id),
      select: {e.id, e.target_agent_profile, e.reconcile_attempt},
      order_by: e.id
    )
    |> Repo.all()
    |> Enum.map(fn {id, profile, attempt} -> {Ecto.UUID.load!(id), profile, attempt} end)
  end

  defp insert_request(room, target_agent_profile, reconcile_attempt, cause_event_seq) do
    id = Ecto.UUID.generate()

    Repo.insert_all("execution_requests", [
      %{
        id: Ecto.UUID.dump!(id),
        workroom_id: Ecto.UUID.dump!(room),
        kind: "chat_turn",
        disposition: "wake",
        access_mode: "writer",
        target_agent_profile: target_agent_profile,
        cause_event_seq: cause_event_seq,
        epoch_id: 0,
        reconcile_attempt: reconcile_attempt,
        state: "running"
      }
    ])

    id
  end

  defp insert_session(ctx, harness_kind, native_session_id) do
    id = Ecto.UUID.generate()

    Repo.insert_all("collected_sessions", [
      %{
        id: Ecto.UUID.dump!(id),
        instance_id: Ecto.UUID.dump!(ctx.instance.id),
        user_id: Ecto.UUID.dump!(ctx.user.id),
        origin_kind: "human",
        project_id: Ecto.UUID.dump!(ctx.project),
        harness_kind: harness_kind,
        native_session_id: native_session_id,
        origin: "local_adhoc",
        started_at: ~U[2026-12-01 10:00:00Z],
        last_activity_at: ~U[2026-12-01 10:05:00Z]
      }
    ])

    id
  end

  defp insert_turn(session_id, turn_seq, content_text) do
    id = Ecto.UUID.generate()

    Repo.insert_all("collected_turns", [
      %{
        id: Ecto.UUID.dump!(id),
        session_id: Ecto.UUID.dump!(session_id),
        incarnation_seq: 1,
        turn_seq: turn_seq,
        role: "user",
        content_text: content_text,
        content_sha256: :crypto.hash(:sha256, content_text),
        occurred_at: ~U[2026-12-01 10:00:01Z]
      }
    ])

    id
  end

  defp insert_archived_event(room, seq, session_id, turn_id, turn_seq) do
    Repo.insert_all("room_events", [
      %{
        workroom_id: Ecto.UUID.dump!(room),
        seq: seq,
        kind: "message",
        author_kind: "agent",
        author_agent_profile: "codex",
        archive_turn_id: Ecto.UUID.dump!(turn_id),
        archive_session_id: Ecto.UUID.dump!(session_id),
        archive_incarnation_seq: 1,
        archive_turn_seq: turn_seq,
        payload: %{body: "archived turn"}
      }
    ])
  end

  defp insert_memory_revision(ctx) do
    note_id = Ecto.UUID.generate()
    revision_id = Ecto.UUID.generate()

    Repo.insert_all("memory_notes", [
      %{
        id: Ecto.UUID.dump!(note_id),
        project_id: Ecto.UUID.dump!(ctx.project),
        slug: "merged-turns-#{System.unique_integer([:positive])}",
        category: "repo_gotcha"
      }
    ])

    Repo.insert_all("memory_revisions", [
      %{
        id: Ecto.UUID.dump!(revision_id),
        note_id: Ecto.UUID.dump!(note_id),
        project_id: Ecto.UUID.dump!(ctx.project),
        revision: 1,
        title: "Merged turns",
        summary_line: "One line",
        body_markdown: "Body",
        authored_by_kind: "human"
      }
    ])

    revision_id
  end

  defp insert_revision_input(revision_id, turn_id) do
    Repo.insert_all("memory_revision_inputs", [
      %{revision_id: Ecto.UUID.dump!(revision_id), turn_id: Ecto.UUID.dump!(turn_id)}
    ])
  end

  defp insert_citation(revision_id, session_id, turn_id, turn_seq) do
    Repo.insert_all("memory_citations", [
      %{
        revision_id: Ecto.UUID.dump!(revision_id),
        turn_id: Ecto.UUID.dump!(turn_id),
        session_id: Ecto.UUID.dump!(session_id),
        incarnation_seq: 1,
        turn_seq: turn_seq,
        excerpt: "legacy only"
      }
    ])
  end
end
