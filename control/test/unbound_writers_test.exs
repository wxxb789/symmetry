defmodule SymmetryControl.UnboundWritersTest do
  @moduledoc """
  Goal 0047a (D7): `resume_gdd`, GDD writer stage admission, and
  interactive writer admission fail visibly with `binding_required` on unbound Tasks,
  before they create a writer run, Control claim, lease, daemon lock, or process.
  Read-only work and bound writers keep their behavior.
  """

  use SymmetryControl.ConnCase, async: false

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Contracts
  alias SymmetryControl.Gdd
  alias SymmetryControl.Repo
  alias SymmetryControl.Runs
  alias SymmetryControl.Workrooms.Admission
  alias SymmetryControl.Workrooms.Driver
  alias SymmetryControl.Worktrees.WriterLock

  @policy :binary.copy(<<9>>, 32)

  setup do
    alice = user(%{"email" => "unbound-alice@example.com"})
    {_session, alice_token} = session_token(alice)
    project = project()
    {instance, instance_token} = instance(alice)
    bundle_id = bundle_revision()

    %{
      alice: alice,
      alice_token: alice_token,
      project: project,
      instance: instance,
      instance_token: instance_token,
      bundle_id: bundle_id
    }
  end

  test "G-E2E: an unbound interactive writer admission fails with binding_required before a run, lease, or claim",
       ctx do
    task_id = task(ctx.project, ctx.alice)
    room = workroom(ctx.project, %{task_id: task_id})
    request_id = request!(room, task_id, kind: "chat_turn", disposition: "wake")

    assert {:error, :binding_required} =
             Admission.admit_next(room, instance_credential(ctx.instance), %{
               request_id: request_id,
               claim_id: Ecto.UUID.generate()
             })

    assert_refused_without_writer_state!(ctx, request_id, task_id)

    # The product boundary reports the refusal instead of admitting the unbound turn.
    resp =
      build_conn()
      |> send_bearer(ctx.instance_token)
      |> json_post("/api/v2/workrooms/#{room}/admit", %{
        "request_id" => request_id,
        "claim_id" => Ecto.UUID.generate()
      })

    assert resp.status == 422
    assert json_body(resp)["error"] == "binding_required"
    assert :ok = Contracts.validate(:wire_error, json_body(resp))
    assert_refused_without_writer_state!(ctx, request_id, task_id)
  end

  test "P-N: resume_gdd on an unbound task fails with binding_required, changes no mode, and enqueues no stage",
       ctx do
    task_id = task(ctx.project, ctx.alice, %{execution_mode: "interactive", mode_generation: 1})
    room = workroom(ctx.project, %{task_id: task_id})
    set_gdd_tuple!(task_id, ctx.bundle_id)

    assert {:error, :binding_required} =
             Gdd.resume_gdd(task_id, user_credential(ctx.alice), %{
               expected_driver_revision: 1,
               expected_mode_generation: 1
             })

    assert task_mode(task_id) == {"interactive", 1, 1}
    assert requests_for_task(task_id) == []
    assert room_events(room) == 0

    resp =
      build_conn()
      |> send_bearer(ctx.alice_token)
      |> send_csrf(ctx.alice_token)
      |> json_post("/api/v2/tasks/#{task_id}/gdd", %{
        "schema_version" => "symmetry.v2.gdd_control_action",
        "action" => "resume_gdd",
        "expected_driver_revision" => 1,
        "expected_mode_generation" => 1
      })

    assert resp.status == 422
    assert json_body(resp)["error"] == "binding_required"
    assert :ok = Contracts.validate(:wire_error, json_body(resp))
    assert task_mode(task_id) == {"interactive", 1, 1}
    assert requests_for_task(task_id) == []
  end

  test "P-N: an unbound GDD writer admission fails with binding_required before a run, lease, or claim",
       ctx do
    task_id = task(ctx.project, ctx.alice, %{execution_mode: "gdd", mode_generation: 1})
    room = workroom(ctx.project, %{task_id: task_id})

    request_id =
      request!(room, task_id, kind: "gdd_stage", stage: "implement", disposition: "stage")

    assert {:error, :binding_required} =
             Admission.admit_next(room, instance_credential(ctx.instance), %{
               request_id: request_id,
               claim_id: Ecto.UUID.generate()
             })

    assert_refused_without_writer_state!(ctx, request_id, task_id)

    resp =
      build_conn()
      |> send_bearer(ctx.instance_token)
      |> json_post("/api/v2/workrooms/#{room}/admit", %{
        "request_id" => request_id,
        "claim_id" => Ecto.UUID.generate()
      })

    assert resp.status == 422
    assert json_body(resp)["error"] == "binding_required"
    assert :ok = Contracts.validate(:wire_error, json_body(resp))
    assert_refused_without_writer_state!(ctx, request_id, task_id)
  end

  test "P-N: an unbound writer stage is not offered as runnable while read-only stages stay listed", ctx do
    unbound_task = task(ctx.project, ctx.alice, %{execution_mode: "gdd", mode_generation: 1})
    unbound_room = workroom(ctx.project, %{task_id: unbound_task})

    writer_request =
      request!(unbound_room, unbound_task,
        kind: "gdd_stage",
        stage: "implement",
        disposition: "stage",
        access_mode: "writer"
      )

    readonly_request =
      request!(unbound_room, unbound_task,
        kind: "gdd_stage",
        stage: "review",
        disposition: "stage",
        access_mode: "readonly",
        cause_event_seq: 0
      )

    listed = Gdd.list_stage_requests_for_instance(ctx.instance.id)
    assert Enum.map(listed, & &1["execution_request_id"]) == [readonly_request]
    assert %{"local_worktree_id" => nil} = hd(listed)

    # A bound writer stage advertises its registered local worktree identity, not its path.
    local_id = String.duplicate("a", 64)
    worktree_id = worktree(ctx.instance, %{local_worktree_id: local_id})

    bound_task =
      task(ctx.project, ctx.alice, %{
        execution_mode: "gdd",
        mode_generation: 1,
        host_instance_id: ctx.instance.id,
        worktree_id: worktree_id
      })

    bound_room = workroom(ctx.project, %{task_id: bound_task})

    bound_request =
      request!(bound_room, bound_task, kind: "gdd_stage", stage: "implement", disposition: "stage", cause_event_seq: 3)

    listed = Gdd.list_stage_requests_for_instance(ctx.instance.id)
    assert Enum.map(listed, & &1["execution_request_id"]) == [readonly_request, bound_request]
    assert %{"local_worktree_id" => ^local_id} = Enum.find(listed, &(&1["execution_request_id"] == bound_request))
    refute Enum.any?(listed, &(&1["execution_request_id"] == writer_request))
  end

  test "P-N: without request_id, read-only admission behind an unbound writer stays reachable", ctx do
    task_id = task(ctx.project, ctx.alice)
    room = workroom(ctx.project, %{task_id: task_id})

    writer_request =
      request!(room, task_id,
        kind: "chat_turn",
        disposition: "wake",
        cause_event_seq: 1
      )

    assert {:error, :binding_required} =
             Admission.admit_next(room, instance_credential(ctx.instance), %{claim_id: Ecto.UUID.generate()})

    readonly_request =
      request!(room, task_id,
        kind: "chat_turn",
        disposition: "wake",
        access_mode: "readonly",
        cause_event_seq: 2
      )

    assert {:ok, admitted} = Admission.admit_next(room, instance_credential(ctx.instance), %{claim_id: Ecto.UUID.generate()})
    assert admitted["access_mode"] == "readonly"
    assert admitted["execution_request_id"] == readonly_request

    assert Repo.one!(
             from(e in "execution_requests",
               where: e.id == type(^writer_request, :binary_id),
               select: e.state
             )
           ) == "pending"

    assert Repo.aggregate(
             from(r in "runs", where: r.execution_request_id == type(^writer_request, :binary_id)),
             :count
           ) == 0

    assert {:error, :binding_required} =
             Admission.admit_next(room, instance_credential(ctx.instance), %{claim_id: Ecto.UUID.generate()})
  end

  test "bound writer admission and unbound read-only admission retain their behavior", ctx do
    local_id = String.duplicate("a", 64)
    worktree_id = worktree(ctx.instance, %{local_worktree_id: local_id})

    bound_task =
      task(ctx.project, ctx.alice, %{
        execution_mode: "gdd",
        mode_generation: 1,
        host_instance_id: ctx.instance.id,
        worktree_id: worktree_id
      })

    bound_room = workroom(ctx.project, %{task_id: bound_task})
    writer_request = request!(bound_room, bound_task, kind: "gdd_stage", stage: "implement", disposition: "stage")

    assert {:ok, admitted} =
             Admission.admit_next(bound_room, instance_credential(ctx.instance), %{
               request_id: writer_request,
               claim_id: Ecto.UUID.generate(),
               local_worktree_id: local_id
             })

    assert admitted["access_mode"] == "writer"
    assert WriterLock.fetch(ctx.instance.id, worktree_id).owner_run_id == admitted["run_id"]

    unbound_task = task(ctx.project, ctx.alice, %{execution_mode: "gdd", mode_generation: 1})
    unbound_room = workroom(ctx.project, %{task_id: unbound_task})

    readonly_request =
      request!(unbound_room, unbound_task,
        kind: "gdd_stage",
        stage: "review",
        disposition: "stage",
        access_mode: "readonly"
      )

    assert {:ok, readonly} =
             Admission.admit_next(unbound_room, instance_credential(ctx.instance), %{
               request_id: readonly_request,
               claim_id: Ecto.UUID.generate()
             })

    assert readonly["access_mode"] == "readonly"
  end

  test "P-B historical: terminal settlement is not Stop for an existing unbound pause", ctx do
    task_id = task(ctx.project, ctx.alice, %{execution_mode: "gdd", mode_generation: 1})

    Repo.update_all(
      from(t in "tasks", where: t.id == type(^task_id, :binary_id)),
      set: [check_policy_sha256: @policy, active_bundle_revision_id: Ecto.UUID.dump!(ctx.bundle_id)]
    )

    room = workroom(ctx.project, %{task_id: task_id})

    writer =
      run(ctx.instance, ctx.alice, room, %{
        task_id: task_id,
        kind: "gdd_stage",
        disposition: "stage",
        access_mode: "writer"
      })

    assert {:ok, %{pausing: true}} =
             Driver.pause_take_over(task_id, user_credential(ctx.alice), %{
               expected_driver_revision: 1,
               expected_mode_generation: 1
             })

    assert {:ok, {:accepted, _}} =
             Runs.settle_terminal(
               writer.run_id,
               Ecto.UUID.generate(),
               %{
                 "claim_id" => writer.claim_id,
                 "state" => "stopped",
                 "outcome" => %{"exit_code" => 0}
               },
               instance_credential(ctx.instance)
             )

    refute Repo.exists?(from(s in "run_stops", where: s.run_id == type(^writer.run_id, :binary_id)))

    assert Repo.one!(
             from(t in "tasks",
               where: t.id == type(^task_id, :binary_id),
               select: {t.pausing_until_stop_of_run_id, t.pausing_until_stop_of_launch_id}
             )
           ) == {Ecto.UUID.dump!(writer.run_id), nil}

    assert {:error, :unproven_stop} =
             Gdd.resume_gdd(task_id, user_credential(ctx.alice), %{
               expected_driver_revision: 2,
               expected_mode_generation: 2
             })
  end

  defp request!(room, task_id, attrs) do
    Admission.insert_request!(%{
      workroom_id: room,
      task_id: task_id,
      kind: Keyword.fetch!(attrs, :kind),
      stage: Keyword.get(attrs, :stage),
      disposition: Keyword.fetch!(attrs, :disposition),
      access_mode: Keyword.get(attrs, :access_mode, "writer"),
      target_agent_profile: Keyword.get(attrs, :target_agent_profile, "codex"),
      cause_event_seq: Keyword.get(attrs, :cause_event_seq, System.unique_integer([:positive])),
      epoch_id: 0
    })
  end

  defp set_gdd_tuple!(task_id, bundle_id) do
    Repo.update_all(
      from(t in "tasks", where: t.id == type(^task_id, :binary_id)),
      set: [check_policy_sha256: @policy, active_bundle_revision_id: Ecto.UUID.dump!(bundle_id)]
    )

    :ok
  end

  defp assert_refused_without_writer_state!(ctx, request_id, task_id) do
    assert Repo.one!(
             from(e in "execution_requests",
               where: e.id == type(^request_id, :binary_id),
               select: e.state
             )
           ) == "pending"

    assert requests_for_task(task_id) == [{"pending", "writer"}]

    assert Repo.aggregate(
             from(r in "runs",
               join: e in "execution_requests",
               on: e.id == r.execution_request_id,
               where: e.task_id == type(^task_id, :binary_id)
             ),
             :count
           ) == 0

    assert Repo.aggregate(
             from(l in "leases",
               join: r in "runs",
               on: r.id == l.run_id,
               join: e in "execution_requests",
               on: e.id == r.execution_request_id,
               where: e.task_id == type(^task_id, :binary_id)
             ),
             :count
           ) == 0

    assert Repo.aggregate(
             from(c in "worktree_claims", where: c.instance_id == type(^ctx.instance.id, :binary_id)),
             :count
           ) == 0
  end

  defp task_mode(task_id) do
    Repo.one!(
      from(t in "tasks",
        where: t.id == type(^task_id, :binary_id),
        select: {t.execution_mode, t.mode_generation, t.driver_revision}
      )
    )
  end

  defp requests_for_task(task_id) do
    Repo.all(
      from(e in "execution_requests",
        where: e.task_id == type(^task_id, :binary_id),
        order_by: e.inserted_at,
        select: {e.state, e.access_mode}
      )
    )
  end

  defp room_events(room) do
    Repo.aggregate(from(e in "room_events", where: e.workroom_id == type(^room, :binary_id)), :count)
  end
end
