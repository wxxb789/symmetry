defmodule SymmetryControl.ExecutionWorld do
  @moduledoc """
  One driver, their instance and a bound Task, plus verbs that move a Run through
  its lifecycle using the same public functions the product uses.

      world = World.new()
      run = World.run!(world)                  # message -> request -> admitted writer
      turn = World.start_turn!(world, run)
      {:ok, {:accepted, _}} = World.settle(run)
      {:ok, _} = World.release(world, run)     # WaitStopped Stop Proof

  World: `%{user, session, instance, project_id, worktree, task_id, room_id}`.
  Run: `%{run_id, claim_id, token, credential, request_id, receipt}`; `receipt` is
  the admission receipt. Verbs without `!` return the production result.

  Time is `SymmetryControl.Clock`, as seen by the test and the processes it calls: `freeze!/0`,
  `advance!/1`, and `travel!/2` to a lease boundary of a run.
  """

  alias SymmetryControl.Clock
  alias SymmetryControl.Db
  alias SymmetryControl.Execution.Fence
  alias SymmetryControl.Execution.Forfeit
  alias SymmetryControl.Fixtures
  alias SymmetryControl.Runs
  alias SymmetryControl.Workrooms.Admission
  alias SymmetryControl.Workrooms.Bind
  alias SymmetryControl.Workrooms.Messages
  alias SymmetryControl.Workrooms.Steering
  alias SymmetryControl.Workrooms.Switches
  alias SymmetryControl.Worktrees
  alias SymmetryControl.Worktrees.Occupancy

  @doc """
  Options: `:user`, `:instance`, `:project_id` (reuse existing ones), `:task`
  (attrs for `Fixtures.task/3`), `bind: false` to leave the Task unbound.
  """
  def new(opts \\ []) do
    user = opts[:user] || Fixtures.user()
    instance = opts[:instance] || Fixtures.enroll(user)
    project_id = opts[:project_id] || Fixtures.project()
    %{task: task, workroom: room} = Fixtures.task(project_id, user, opts[:task] || %{})

    world = %{
      user: user,
      session: Fixtures.sign_in(user),
      instance: instance,
      project_id: project_id,
      worktree: Fixtures.worktree(instance),
      task_id: task.id,
      room_id: room.id
    }

    if Keyword.get(opts, :bind, true), do: bind!(world)
    world
  end

  def bind!(world) do
    {:ok, _} =
      Bind.bind_task(world.task_id, world.session, %{
        instance_id: world.instance.id,
        local_worktree_id: world.worktree.local_id,
        expected_driver_revision: Db.row!("tasks", id: world.task_id).driver_revision
      })

    world
  end

  @doc "A driver message. Returns the `post_message` receipt."
  def post!(world, body, attrs \\ %{}) do
    attrs = Map.merge(%{body: body, client_msg_id: Fixtures.unique("msg")}, Map.new(attrs))
    {:ok, receipt} = Messages.post_message(world.room_id, world.session, attrs)
    receipt
  end

  @doc "Mentions an agent and returns the queued request id. `:access` `:writer` | `:readonly`, `:agent`."
  def request!(world, opts \\ []) do
    agent = Keyword.get(opts, :agent, "codex")
    readonly = if Keyword.get(opts, :access, :writer) == :readonly, do: [agent], else: []
    %{seq: seq} = post!(world, "@#{agent} please work", %{readonly_targets: readonly})

    Db.row!("execution_requests", workroom_id: world.room_id, cause_event_seq: seq, target_agent_profile: agent).id
  end

  @doc "Admits the next runnable request. Attrs override `claim_id`, `local_worktree_id`, `request_id`."
  def admit(world, attrs \\ %{}) do
    attrs =
      Map.merge(%{claim_id: Ecto.UUID.generate(), local_worktree_id: world.worktree.local_id}, Map.new(attrs))

    Admission.admit_next(world.room_id, world.instance.credential, attrs)
  end

  def admit!(world, attrs \\ %{}) do
    {:ok, receipt} = admit(world, attrs)
    run_id = receipt["run_id"]
    {:ok, credential} = SymmetryControl.Accounts.authenticate_run(run_id, receipt["run_token"])

    %{
      run_id: run_id,
      claim_id: receipt["claim_id"],
      token: receipt["run_token"],
      credential: credential,
      request_id: receipt["execution_request_id"],
      receipt: receipt
    }
  end

  @doc "`request!/2` then `admit!/2` of that request."
  def run!(world, opts \\ []), do: admit!(world, %{request_id: request!(world, opts)})

  @doc "Opens a turn and returns its receipt (`receipt.turn_id`)."
  def start_turn!(_world, run, attrs \\ %{}) do
    {:ok, receipt} = Steering.start_turn(run.run_id, run.credential, turn_attrs(run, attrs))
    receipt
  end

  def turn_attrs(run, attrs \\ %{}) do
    Map.merge(
      %{
        turn_id: Fixtures.unique("turn"),
        steer_mode: "native_mid_turn",
        redaction_version: run.receipt["redaction_version"],
        claim_id: run.claim_id
      },
      Map.new(attrs)
    )
  end

  def publish(world, run, turn_id, body, attrs \\ %{}) do
    attrs = Map.merge(%{turn_id: turn_id, body: body, claim_id: run.claim_id}, Map.new(attrs))
    Messages.publish_reply(world.room_id, run.run_id, run.credential, attrs)
  end

  def terminal_body(run, transition_id, state) do
    %{
      "schema_version" => "symmetry.v2.terminal_transition",
      "claim_id" => run.claim_id,
      "transition_id" => transition_id,
      "state" => state
    }
  end

  def settle(run, state \\ "succeeded", transition_id \\ Fixtures.unique("transition")),
    do: Runs.settle_terminal(run.run_id, transition_id, terminal_body(run, transition_id, state), run.credential)

  @doc "The daemon's deterministic End for a run it never launched (NoLaunchStop precondition)."
  def settle_prelaunch(run), do: settle(run, "failed", "prelaunch-" <> binary_part(Fixtures.sha256(run.run_id), 0, 32))

  def stop_proof(run, mechanism \\ "linux_process_group") do
    %{"run_id" => run.run_id, "claim_id" => run.claim_id, "os_mechanism" => mechanism, "wait_stopped" => true}
  end

  def release_attrs(world, run) do
    %{
      "schema_version" => "symmetry.v2.worktree_release",
      "local_worktree_id" => world.worktree.local_id,
      "stop_proof" => stop_proof(run)
    }
  end

  @doc "Reports a WaitStopped Stop Proof and releases the Writer Lock."
  def release(world, run), do: Worktrees.release(release_attrs(world, run), world.instance.credential)

  def no_launch_stop(world, run) do
    Worktrees.no_launch_stop(
      %{"run_id" => run.run_id, "claim_id" => run.claim_id, "local_worktree_id" => world.worktree.local_id},
      world.instance.credential
    )
  end

  def revoke(world), do: Forfeit.revoke_instance(world.instance.id, world.user.id)
  def forfeit(world, opts \\ []), do: Forfeit.forfeit_instance(world.instance.id, world.user.id, opts)

  @doc "The world's Occupancy claim (`Occupancy.owner/2`)."
  def claim(world), do: Occupancy.owner(world.instance.id, world.worktree.id)

  # Agent Switch

  @doc "The driver asks to move `run` to another agent. Attrs override the command."
  def initiate_switch(world, run, attrs \\ %{}) do
    command = %{
      from_run_id: run.run_id,
      to_agent_profile: "claude_code",
      expected_driver_revision: Db.row!("tasks", id: world.task_id).driver_revision
    }

    Switches.initiate(world.task_id, world.session, Map.merge(command, Map.new(attrs)))
  end

  def initiate_switch!(world, run) do
    {:ok, %{switch_id: switch_id}} = initiate_switch(world, run)
    switch_id
  end

  @doc "The daemon's fidelity report for a lossless conversion."
  def fidelity(overrides \\ %{}) do
    losses =
      ~w(encrypted_thinking_stripped role_flattened aborted_partial_tool truncated_tool_output
         fallback_constructed_context)

    Map.merge(
      %{
        "converted" => true,
        "installed" => true,
        "loaded" => true,
        "resumed" => nil,
        "seeded_target_session_id" => "seeded-session",
        "losses" => Map.new(losses, &{&1, 0})
      },
      overrides
    )
  end

  def switch_stop_body(switch_id, proof) do
    %{
      "schema_version" => "symmetry.v2.switch_receipt",
      "switch_id" => switch_id,
      "stop_proof" => proof,
      "fidelity" => fidelity()
    }
  end

  @doc "The source daemon's Stop Proof for a pending switch."
  def switch_stop(world, run, switch_id, proof \\ nil) do
    body = switch_stop_body(switch_id, proof || stop_proof(run))
    Runs.record_stop_proof(switch_id, body, world.instance.credential)
  end

  def switch_completion(run, switch_id, overrides \\ %{}) do
    Map.merge(
      %{
        "schema_version" => "symmetry.v2.switch_completion",
        "switch_id" => switch_id,
        "outcome" => "completed",
        "stop_proof" => stop_proof(run),
        "fidelity" => fidelity()
      },
      overrides
    )
  end

  def complete_switch(world, switch_id, body), do: Switches.complete(switch_id, world.instance.credential, body)

  # Time

  def freeze!(at \\ DateTime.utc_now()) do
    Clock.put_test_time(at)
    Clock.now()
  end

  def advance!(seconds), do: freeze!(DateTime.shift(Clock.now(), second: seconds))

  def lease_expires_at(run), do: Db.row!("leases", run_id: run.run_id).expires_at

  @doc """
  Puts the clock on a boundary of the run's lease: `:expiry` (still live),
  `:expired`, `:grace_end` (last settling instant) or `:past_grace`.
  """
  def travel!(run, boundary) do
    {seconds, micros} =
      case boundary do
        :expiry -> {0, 0}
        :expired -> {0, 1}
        :grace_end -> {Fence.terminal_grace_seconds(), 0}
        :past_grace -> {Fence.terminal_grace_seconds(), 1}
      end

    run
    |> lease_expires_at()
    |> DateTime.shift(second: seconds)
    |> DateTime.add(micros, :microsecond)
    |> freeze!()
  end

  @doc "Lets the reaper End the run: travels past grace and runs `Runs.expire_run/1`."
  def expire!(run) do
    travel!(run, :past_grace)
    {:ok, :expired} = Runs.expire_run(run.run_id)
    :ok
  end
end
