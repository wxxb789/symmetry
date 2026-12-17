defmodule SymmetryControl.Gdd.ReadbackSettlementTest do
  use SymmetryControl.DataCase, async: false

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Gdd
  alias SymmetryControl.Gdd.Intents
  alias SymmetryControl.Repo
  alias SymmetryControl.Runs

  @subject "0123456789abcdef0123456789abcdef01234567"
  @policy :binary.copy(<<7>>, 32)

  setup do
    alice = user(%{"email" => "readback-#{System.unique_integer([:positive])}@example.com"})
    project = project()
    {instance, _token} = instance(alice)
    bundle_id = bundle_revision()

    task =
      task(project, alice, %{
        execution_mode: "gdd",
        mode_generation: 1,
        title: "GDD readback task",
        host_instance_id: instance.id
      })

    Repo.update_all(
      from(t in "tasks", where: t.id == type(^task, :binary_id)),
      set: [check_policy_sha256: @policy, active_bundle_revision_id: Ecto.UUID.dump!(bundle_id)]
    )

    room = workroom(project, %{task_id: task})

    %{alice: alice, project: project, instance: instance, task: task, room: room, bundle_id: bundle_id}
  end

  test "readback settlement of an unresolved intent is accepted instead of rolling back as a conflict", ctx do
    cases = [
      {"implement", "gdd_stage", "unknown_needs_readback", "succeeded"},
      {"simplify", "gdd_stage", "unknown_needs_readback", "failed"},
      {"review", "gdd_stage", "potentially_issued", "succeeded"},
      {"gates", "gate_check", "potentially_issued", "failed"}
    ]

    for {stage, request_kind, readback_state, terminal_state} <- cases do
      run = stage_run(ctx, request_kind, stage, "stage", @subject)
      {:ok, intent, :created} = Gdd.create_intent(base(ctx, stage), instance_cred(ctx))

      {:ok, _admitted, :admitted} =
        Gdd.admit_intent(intent.id, ctx.instance.id, run.run_id,
          fence: %{claim_id: run.claim_id, generation: run.generation, runtime_epoch: 0}
        )

      # A conservative receipt parks the intent in a readback state that is ALSO final.
      assert {:ok, {:accepted, _payload}} =
               Intents.record_receipt(
                 intent.action_key,
                 receipt_body(ctx, intent, stage, readback_state, %{"note" => "awaiting readback"}),
                 instance_cred(ctx)
               )

      assert intent_state(intent.id) == readback_state

      assert {:ok, {:accepted, _}} =
               Runs.settle_terminal(
                 run.run_id,
                 "readback-#{stage}",
                 %{
                   "schema_version" => "symmetry.v2.terminal_transition",
                   "generation" => 1,
                   "claim_id" => run.claim_id,
                   "transition_id" => "readback-#{stage}",
                   "state" => terminal_state,
                   "runtime_epoch" => 0,
                   "outcome" => %{"exit_code" => if(terminal_state == "succeeded", do: 0, else: 1)}
                 },
                 instance_cred(ctx)
               )

      # Readback-confirmed settlement MUST transition the parked intent, never `:idempotency_conflict`.
      assert {:ok, {:accepted, _payload}} =
               Intents.record_receipt(
                 intent.action_key,
                 receipt_body(ctx, intent, stage, terminal_state, terminal_receipt(stage, terminal_state)),
                 instance_cred(ctx)
               )

      assert intent_state(intent.id) == terminal_state
    end
  end

  defp receipt_body(ctx, intent, stage, state, remote_receipt) do
    %{
      "schema_version" => "symmetry.v2.gdd_stage_receipt",
      "action_key" => intent.action_key,
      "task_id" => ctx.task,
      "stage" => stage,
      "subject_commit_oid" => @subject,
      "state" => state,
      "remote_receipt" => remote_receipt
    }
  end

  defp terminal_receipt("review", "succeeded"), do: %{"verdict" => "approved", "verified_head_oid" => @subject}

  defp terminal_receipt("gates", "succeeded"),
    do: %{"passed" => true, "outcome" => "passed", "verified_head_oid" => @subject}

  defp terminal_receipt(_stage, "succeeded"), do: %{"passed" => true, "verified_head_oid" => @subject}
  defp terminal_receipt(_stage, "failed"), do: %{"outcome" => "failed"}

  defp intent_state(intent_id) do
    Repo.one!(from(g in "gdd_stage_intents", where: g.id == type(^intent_id, :binary_id), select: g.state))
  end

  defp base(ctx, stage) do
    %{
      task_id: ctx.task,
      mode_generation: 1,
      stage: stage,
      subject_commit_oid: @subject,
      contract_rev: 1,
      check_policy_sha256: @policy,
      bundle_revision_id: ctx.bundle_id
    }
  end

  defp instance_cred(ctx), do: %Credential{kind: :instance_token, instance_id: ctx.instance.id}

  defp stage_run(ctx, kind, stage, disposition, subject_oid) do
    fx =
      run(ctx.instance, ctx.alice, ctx.room, %{
        task_id: ctx.task,
        kind: kind,
        disposition: disposition,
        access_mode: "readonly"
      })

    Repo.update_all(
      from(e in "execution_requests", where: e.id == type(^fx.request_id, :binary_id)),
      set: [stage: stage]
    )

    Repo.update_all(
      from(r in "runs", where: r.id == type(^fx.run_id, :binary_id)),
      set: [subject_commit_oid: subject_oid, bundle_revision_id: Ecto.UUID.dump!(ctx.bundle_id)]
    )

    fx
  end
end
