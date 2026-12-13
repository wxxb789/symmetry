defmodule SymmetryControl.HarnessKindMigrationTest do
  use SymmetryControl.DataCase, async: false

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Repo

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

  defp apply_migration do
    unless Code.ensure_loaded?(SymmetryControl.Repo.Migrations.CanonicalClaudeCodeHarnessKind) do
      Code.compile_file(@migration)
    end

    for statement <- apply(SymmetryControl.Repo.Migrations.CanonicalClaudeCodeHarnessKind, :statements, []) do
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
end
