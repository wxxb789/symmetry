defmodule SymmetryControl.Workrooms.Switches do
  @moduledoc """
  Durable same-worktree agent switch handoffs.

  Initiation fences the physical writer claim with `active_switch_id` and issues one
  `abort`. Completion is accepted only after the daemon has recorded a same-owner
  `WaitStopped` proof; a timeout or dropped proof never admits the target writer.
  The `switch_receipt` reports `converted`, `installed`, `loaded`, and `resumed`
  independently, with itemized loss counts.
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.CanonicalJson
  alias SymmetryControl.Clock
  alias SymmetryControl.Execution.Fence
  alias SymmetryControl.Params
  alias SymmetryControl.Repo
  alias SymmetryControl.Runs
  alias SymmetryControl.UUID
  alias SymmetryControl.Workrooms.Admission
  alias SymmetryControl.Workrooms.Approvals
  alias SymmetryControl.Workrooms.Command
  alias SymmetryControl.Workrooms.Driver
  alias SymmetryControl.Workrooms.EventLog
  alias SymmetryControl.Workrooms.Notify
  alias SymmetryControl.Workrooms.StateVersion
  alias SymmetryControl.Worktrees.RunStops
  alias SymmetryControl.Worktrees.WriterLock

  @active_run_states ["claimed", "running", "stopping"]
  @terminal_handoff_states ["completed", "aborted", "superseded"]

  @spec initiate(String.t(), Credential.t(), map()) :: {:ok, map()} | {:error, term()}
  def initiate(task_id, credential, attrs) do
    if credential.kind == :user_session do
      to_profile = Params.get(attrs, :to_agent_profile)
      from_run_id = Params.get(attrs, :from_run_id)
      expected_revision = Params.get(attrs, :expected_driver_revision)

      cond do
        not valid_profile?(to_profile) -> {:error, :invalid_agent_profile}
        not match?({:ok, _}, UUID.cast(from_run_id)) -> {:error, :invalid_run}
        not is_integer(expected_revision) -> {:error, :invalid_driver_revision}
        true -> do_initiate(task_id, credential, to_profile, from_run_id, expected_revision, attrs)
      end
    else
      {:error, :unauthorized_credential_class}
    end
  end

  defp do_initiate(task_id, credential, to_profile, from_run_id, expected_revision, attrs) do
    # P2-07 & P2-05: Browser callers never supply trusted source_end_offset; only
    # authoritative Control/daemon observed sequence is persisted, and every accepted
    # semantic input is hashed into the switch receipt canonical digest.
    cmd_attrs = %{
      client_command_id: Params.get(attrs, :client_command_id),
      digest: %{
        "task_id" => task_id,
        "from_run_id" => from_run_id,
        "to_agent_profile" => to_profile,
        "expected_driver_revision" => expected_revision
      }
    }

    {:task, task_id}
    |> Command.run(
      credential,
      "switch_agent",
      cmd_attrs,
      fn ctx -> Driver.authorize_task_member!(ctx.task, credential) end,
      fn ctx -> do_initiate_locked(ctx, credential, to_profile, from_run_id, expected_revision) end,
      lock_worktree_scope: true,
      require_cutover_open: true
    )
    |> case do
      {:ok, stored} -> {:ok, initiate_receipt(stored)}
      {:error, reason} -> {:error, reason}
    end
  end

  defp initiate_receipt(stored) do
    replayed = stored["replayed"] == true

    %{
      switch_id: stored["switch_id"],
      state: stored["state"],
      event: if(replayed, do: nil, else: stored["event"]),
      approval_events: if(replayed, do: [], else: stored["approval_events"] || []),
      abort_command: if(replayed, do: nil, else: stored["abort_command"]),
      replayed: replayed
    }
  end

  defp do_initiate_locked(ctx, credential, to_profile, from_run_id, expected_revision) do
    task = ctx.task
    room = ctx.room
    room_ids = ctx.bound_room_ids

    cond do
      task.driver_user_id != credential.user_id -> Repo.rollback(:driver_required)
      task.driver_revision != expected_revision -> Repo.rollback(:driver_revision_mismatch)
      is_nil(task.worktree_id) -> Repo.rollback(:worktree_required)
      is_nil(task.host_instance_id) -> Repo.rollback(:host_instance_required)
      true -> :ok
    end

    run = Fence.lock_run!(from_run_id)
    request = Fence.lock_request!(run.execution_request_id)

    if request.workroom_id != room.id or
         (run.instance_id != task.host_instance_id && not is_nil(task.host_instance_id)) do
      Repo.rollback(:run_not_in_room)
    end

    if run.state not in @active_run_states, do: Repo.rollback(:run_not_active)

    claim = WriterLock.lock!(task.host_instance_id, task.worktree_id)

    if is_nil(claim), do: Repo.rollback(:worktree_claim_not_found)

    cond do
      not is_nil(claim.active_switch_id) ->
        replay = replay_active_switch!(claim, run, to_profile)
        stored = %{"switch_id" => replay.switch_id, "state" => replay.state}
        {:replay_store, stored, stored, Enum.map(room_ids, &{:room_state, &1})}

      claim.owner_run_id != run.id ->
        Repo.rollback(:worktree_claim_not_owned)

      not is_map(claim.owner_fence) ->
        Repo.rollback(:ownership_lost)

      true ->
        switch_id = Ecto.UUID.generate()

        # Prefer daemon-verified run.harness_session_id (or claim owner_fence.owner_session_id)
        # over human-supplied source_session_id; never default to a turn ID.
        verified_session =
          non_empty(run.harness_session_id) ||
            non_empty(Map.get(claim.owner_fence, "owner_session_id"))

        # P2-05 & P2-07: Leave source_end_offset as nil when no native source boundary has
        # been verified (NEVER stuff run.observed_room_seq into source_end_offset!).
        verified_offset = nil

        Repo.insert_all("agent_switch_handoffs", [
          %{
            task_id: Ecto.UUID.dump!(task.id),
            worktree_id: Ecto.UUID.dump!(task.worktree_id),
            switch_id: Ecto.UUID.dump!(switch_id),
            from_run_id: Ecto.UUID.dump!(run.id),
            from_fence: claim.owner_fence,
            to_agent_profile: to_profile,
            source_session_id: verified_session,
            source_end_offset: verified_offset,
            room_seq_cut: room.room_seq,
            state: "pending"
          }
        ])

        WriterLock.fence_for_switch!(claim, switch_id, run.id)
        Runs.update!(run.id, state: "stopping")

        abort =
          Command.insert_run_command!(run.id, "abort", payload: %{"reason" => "agent_switch", "switch_id" => switch_id})

        event =
          EventLog.append!(room, %{
            kind: "relay_state",
            author_kind: "user",
            author_user_id: credential.user_id,
            payload: %{
              "relay_kind" => "agent_switch",
              "state" => "stopping",
              "switch_id" => switch_id,
              "from_run_id" => run.id,
              "to_agent_profile" => to_profile,
              "room_seq_cut" => room.room_seq
            }
          })

        approval_events = Approvals.expire_for_run!(%{room | room_seq: event["seq"]}, run.id)
        Enum.each(room_ids, &StateVersion.bump!/1)

        stored = %{"switch_id" => switch_id, "state" => "pending", "event_seq" => event["seq"]}

        receipt =
          Map.merge(stored, %{
            "event" => event,
            "approval_events" => approval_events,
            "abort_command" => abort
          })

        notifications =
          [
            {:event, event},
            {:events, approval_events},
            {:run_command, room.id, abort},
            {:preview_invalidate, room.id, %{run_id: run.id}}
          ] ++ Enum.map(room_ids, &{:room_state, &1})

        {:store, stored, receipt, notifications}
    end
  end

  @spec complete(String.t(), Credential.t(), map()) :: {:ok, map()} | {:error, term()}
  def complete(switch_id, %Credential{kind: :instance_token, instance_id: instance_id} = credential, body) do
    case fetch_handoff(switch_id) do
      nil ->
        {:error, :switch_not_found}

      handoff ->
        if handoff.instance_id == instance_id do
          do_complete(handoff, credential, body)
        else
          {:error, :unauthorized}
        end
    end
  end

  def complete(_switch_id, _credential, _body), do: {:error, :unauthorized}

  @doc """
  Reads an authorized switch handoff record for the owning host instance so the daemon
  verifies Control's authoritative `(worktree_id, local_worktree_id, from_run_id, from_fence,
  to_agent_profile, source_session_id, source_end_offset)` BEFORE emitting stop proof or
  converting sessions (P1-09, P2-05).
  """
  @spec get_handoff(String.t(), Credential.t()) :: {:ok, map()} | {:error, term()}
  def get_handoff(switch_id, %Credential{kind: :instance_token, instance_id: instance_id}) do
    case fetch_handoff(switch_id) do
      nil ->
        {:error, :switch_not_found}

      handoff ->
        if handoff.instance_id == instance_id do
          local_worktree_id =
            Repo.one(
              from(w in "worktrees",
                where: w.id == type(^handoff.worktree_id, :binary_id),
                select: w.local_worktree_id
              )
            )

          workroom_id =
            Repo.one(
              from(wr in "workrooms",
                where: wr.task_id == type(^handoff.task_id, :binary_id),
                select: wr.id
              )
            )

          contract_body =
            Repo.one(
              from(c in "task_contract_revisions",
                where: c.task_id == type(^handoff.task_id, :binary_id),
                order_by: [desc: c.revision],
                limit: 1,
                select: c.body
              )
            )

          plan_items =
            from(p in "task_plan_items",
              where: p.task_id == type(^handoff.task_id, :binary_id),
              order_by: [asc: p.ordinal, asc: p.inserted_at],
              limit: 200,
              select: %{title: p.title, state: p.state}
            )
            |> Repo.all()
            |> Enum.map(fn item -> "- [#{item.state}] #{item.title}" end)

          tail_turns =
            if workroom_id do
              workroom_id
              |> UUID.string()
              |> EventLog.list(before_seq: (handoff.room_seq_cut || 0) + 1, limit: 15)
              |> Map.fetch!(:events)
              |> Enum.reject(&(&1["kind"] == "quarantined_tombstone"))
              |> Enum.flat_map(fn ev ->
                case get_in(ev, ["payload", "body"]) do
                  body when is_binary(body) and body != "" -> ["[seq #{ev["seq"]} #{ev["kind"]}] #{body}"]
                  _ -> []
                end
              end)
            else
              []
            end

          {:ok,
           %{
             "switch_id" => handoff.switch_id,
             "task_id" => handoff.task_id,
             "workroom_id" => UUID.string(workroom_id),
             "worktree_id" => handoff.worktree_id,
             "local_worktree_id" => local_worktree_id,
             "from_run_id" => handoff.from_run_id,
             "from_fence" => handoff.from_fence || %{},
             "to_agent_profile" => handoff.to_agent_profile,
             "source_session_id" => handoff.source_session_id,
             "source_end_offset" => handoff.source_end_offset,
             "room_seq_cut" => handoff.room_seq_cut,
             "contract" => contract_body,
             "plan" => plan_items,
             "tail_turns" => tail_turns,
             "state" => handoff.state
           }}
        else
          {:error, :unauthorized}
        end
    end
  end

  def get_handoff(_switch_id, _credential), do: {:error, :unauthorized_credential_class}

  @doc """
  Records the post-launch native resume outcome (`resumed: true|false`) for a completed
  switch handoff after replacement writer B has actually launched and consumed the seed (P2-05).
  """
  @spec record_resumed(String.t(), Credential.t(), map()) :: {:ok, map()} | {:error, term()}
  def record_resumed(switch_id, %Credential{kind: :instance_token, instance_id: instance_id}, attrs) do
    resumed = Params.get(attrs, :resumed)
    run_id = Params.get(attrs, :run_id)
    turn_id = Params.get(attrs, :turn_id)
    native_session_id = Params.get(attrs, :native_session_id)

    # P2-05: Require explicit non-empty `turn_id` and `native_session_id` (no nil wildcards
    # and no fallback to `wake_run.last_turn_id`!).
    valid_turn_id? = is_binary(turn_id) and String.trim(turn_id) != ""
    valid_session_id? = is_binary(native_session_id) and String.trim(native_session_id) != ""

    if is_boolean(resumed) and match?({:ok, _}, UUID.cast(run_id)) and valid_turn_id? and valid_session_id? do
      turn_id = String.trim(turn_id)
      native_session_id = String.trim(native_session_id)

      result =
        Repo.transaction(fn ->
          handoff = fetch_handoff(switch_id)

          cond do
            is_nil(handoff) ->
              Repo.rollback(:switch_not_found)

            handoff.instance_id != instance_id ->
              Repo.rollback(:unauthorized)

            handoff.state != "completed" ->
              Repo.rollback(:switch_fence_lost)

            true ->
              {_task, room} = Command.lock_task_and_room_by_task!(handoff.task_id)
              locked = lock_handoff!(switch_id)
              fidelity = locked.fidelity || %{}

              # P2-05: Verify submitted run_id belongs to THIS switch's wake execution_request
              # on THIS instance, has actually COMPLETED/SETTLED a real native turn
              # (`last_turn_id != nil` and `active_turn_id == nil`), and forbid claiming `resumed: true` for
              # non-converted / Constructed Context handoffs or without a verified native_session_id
              # distinct from the admission-initialized default (`"session-" <> run_id`)!
              wake_run =
                Repo.one(
                  from(r in "runs",
                    join: e in "execution_requests",
                    on: e.id == r.execution_request_id,
                    where:
                      r.id == type(^UUID.cast!(run_id), :binary_id) and
                        r.instance_id == type(^instance_id, :binary_id) and
                        e.task_id == type(^locked.task_id, :binary_id) and
                        fragment("?->>'switch_id' = ?", e.seed_payload, ^locked.switch_id),
                    select: %{
                      id: r.id,
                      harness_session_id: r.harness_session_id,
                      state: r.state,
                      active_turn_id: r.active_turn_id,
                      last_turn_id: r.last_turn_id,
                      observed_native_session_id: r.observed_native_session_id
                    }
                  )
                )

              seeded_session = fidelity["seeded_target_session_id"]
              existing_resumed = fidelity["resumed"]

              turn_completed? =
                not is_nil(wake_run) and
                  is_nil(wake_run.active_turn_id) and
                  is_binary(wake_run.last_turn_id) and wake_run.last_turn_id != "" and
                  wake_run.last_turn_id == turn_id

              # P2-05: Verify the independently observed provider session ID stored directly
              # on the settled run record (`runs.observed_native_session_id`, independent of
              # whether the turn emitted visible prose, silent NO_REPLY, mutation receipt, or held draft)!
              observed_turn_session =
                if turn_completed? do
                  wake_run.observed_native_session_id
                end

              session_verified? =
                not is_nil(wake_run) and
                  is_binary(native_session_id) and native_session_id != "" and
                  native_session_id != "session-" <> run_id and
                  is_binary(observed_turn_session) and observed_turn_session != "" and
                  observed_turn_session == native_session_id and
                  is_binary(seeded_session) and seeded_session != "" and
                  seeded_session != "session-" <> run_id and
                  native_session_id == seeded_session

              stored_run_id = fidelity["resumed_run_id"]
              stored_turn_id = fidelity["resumed_turn_id"]
              stored_session_id = fidelity["observed_native_session_id"]

              cond do
                is_nil(wake_run) ->
                  Repo.rollback(:run_not_in_room)

                # P2-05: Exact idempotent replay requires non-nil, exact match on ALL four fields
                # `(resumed, run_id, turn_id, native_session_id)` — zero nil wildcards!
                not is_nil(existing_resumed) ->
                  if existing_resumed == resumed and
                       is_binary(stored_run_id) and stored_run_id == run_id and
                       is_binary(stored_turn_id) and stored_turn_id == turn_id and
                       is_binary(stored_session_id) and stored_session_id == native_session_id do
                    %{
                      "switch_id" => locked.switch_id,
                      "run_id" => run_id,
                      "turn_id" => turn_id,
                      "resumed" => resumed,
                      "replayed" => true,
                      "observed_native_session_id" => native_session_id,
                      "fidelity" => fidelity,
                      "event" => nil
                    }
                  else
                    Repo.rollback(:idempotency_conflict)
                  end

                resumed == true and
                    (fidelity["converted"] != true or fidelity["installed"] != true or fidelity["loaded"] != true) ->
                  Repo.rollback(:invalid_fidelity)

                not turn_completed? ->
                  Repo.rollback(:invalid_fidelity)

                resumed == true and not session_verified? ->
                  Repo.rollback(:invalid_fidelity)

                true ->
                  updated_fidelity =
                    fidelity
                    |> Map.put("resumed", resumed)
                    |> Map.put("resumed_run_id", run_id)
                    |> Map.put("resumed_turn_id", turn_id)
                    |> Map.put("observed_native_session_id", native_session_id)

                  now = Clock.now()

                  Repo.update_all(
                    from(h in "agent_switch_handoffs", where: h.id == type(^locked.id, :binary_id)),
                    set: [fidelity: updated_fidelity, updated_at: now]
                  )

                  # P2-05: Project confirmed resume status durably onto the room's switch_receipt
                  # by appending a durable sequenced `switch_receipt` event (keeping prior
                  # room_events rows strictly append-only) so both live and cold readers observe
                  # the exact confirmed `resumed` state!
                  event =
                    EventLog.append!(room, %{
                      kind: "switch_receipt",
                      author_kind: "system",
                      source_run_id: run_id,
                      source_turn_id: turn_id,
                      payload: %{
                        "switch_id" => locked.switch_id,
                        "worktree_id" => locked.worktree_id,
                        "from_run_id" => locked.from_run_id,
                        "resumed_run_id" => run_id,
                        "resumed_turn_id" => turn_id,
                        "observed_native_session_id" => native_session_id,
                        "to_agent_profile" => locked.to_agent_profile,
                        "stop_proof" => locked.stop_proof,
                        "fidelity" => updated_fidelity
                      }
                    })

                  StateVersion.bump!(room.id)

                  %{
                    "switch_id" => locked.switch_id,
                    "run_id" => run_id,
                    "turn_id" => turn_id,
                    "resumed" => resumed,
                    "replayed" => false,
                    "observed_native_session_id" => native_session_id,
                    "fidelity" => updated_fidelity,
                    "event" => event,
                    "room_id" => room.id
                  }
              end
          end
        end)

      with {:ok, payload} <- result do
        if payload["event"], do: Notify.event(payload["event"])
        if payload["room_id"], do: Notify.room_state(payload["room_id"])
        {:ok, payload |> Map.delete("event") |> Map.delete("room_id")}
      end
    else
      {:error, :invalid_fidelity}
    end
  end

  def record_resumed(_switch_id, _credential, _attrs), do: {:error, :unauthorized_credential_class}

  defp do_complete(handoff, credential, body) do
    outcome = Params.get(body, :outcome)
    fidelity = Params.get(body, :fidelity)
    stop_proof = Params.get(body, :stop_proof)
    body_switch_id = Params.get(body, :switch_id)
    body_worktree_id = Params.get(body, :worktree_id)
    body_from_run_id = Params.get(body, :from_run_id)

    cond do
      body_switch_id != handoff.switch_id or
        body_worktree_id != handoff.worktree_id or
          body_from_run_id != handoff.from_run_id ->
        {:error, :switch_identity_mismatch}

      outcome not in ["completed", "aborted"] ->
        {:error, :invalid_outcome}

      not WriterLock.valid_stop_proof?(stop_proof) ->
        {:error, :unproven_stop}

      true ->
        case normalize_fidelity(fidelity) do
          {:ok, normalized_fidelity} ->
            if outcome == "completed" and
                 not valid_seeded_session?(Params.get(normalized_fidelity, :seeded_target_session_id)) do
              {:error, :invalid_seeded_session}
            else
              normalized_body = Map.put(body, "fidelity", normalized_fidelity)
              run_completion(handoff, credential, outcome, normalized_fidelity, stop_proof, normalized_body)
            end

          :error ->
            {:error, :invalid_fidelity}
        end
    end
  end

  defp run_completion(handoff, credential, outcome, fidelity, stop_proof, body) do
    {:task, handoff.task_id}
    |> Command.run(
      credential,
      "switch_complete",
      %{},
      fn ctx -> Driver.authorize_task_member!(ctx.task, credential) end,
      fn ctx ->
        room_ids = ctx.bound_room_ids
        locked = lock_handoff!(handoff.switch_id)
        Fence.verify_instance_active!(credential)

        if locked.state in @terminal_handoff_states do
          RunStops.verify_switch_replay!(locked.worktree_id, locked.from_run_id, locked.from_fence, stop_proof)
          receipt = replay_completion!(locked, body)
          {:replay_store, receipt, receipt, Enum.map(room_ids, &{:room_state, &1})}
        else
          if locked.state != "stop_proven", do: Repo.rollback(:stop_not_proven)

          if not RunStops.verify_switch_replay!(locked.worktree_id, locked.from_run_id, locked.from_fence, stop_proof) and
               CanonicalJson.sha256(locked.stop_proof) != CanonicalJson.sha256(stop_proof),
             do: Repo.rollback(:stop_proof_mismatch)

          if is_nil(locked.terminal_transition_id), do: Repo.rollback(:stop_not_proven)

          claim = WriterLock.lock!(ctx.task.host_instance_id, ctx.task.worktree_id)
          if is_nil(claim), do: Repo.rollback(:worktree_claim_not_found)
          if not is_nil(claim.owner_run_id), do: Repo.rollback(:replacement_owner_present)
          if claim.active_switch_id != locked.switch_id, do: Repo.rollback(:switch_fence_lost)

          receipt =
            apply_completion!(ctx.room, ctx.task, locked, claim, outcome, fidelity, body, room_ids)

          notifications =
            [
              {:event, receipt.event},
              {:preview_invalidate, ctx.room.id, %{run_id: handoff.from_run_id}}
            ] ++ Enum.map(room_ids, &{:room_state, &1})

          {receipt, notifications}
        end
      end,
      lock_worktree_scope: true
    )
    |> case do
      {:ok, stored} -> {:ok, completion_receipt(stored)}
      {:error, reason} -> {:error, reason}
    end
  end

  defp completion_receipt(stored) do
    base = %{
      switch_id: stored["switch_id"],
      state: stored["state"],
      fidelity: stored["fidelity"],
      event: stored["event"],
      replayed: stored["replayed"] == true
    }

    base
    |> then(fn map ->
      if Map.has_key?(stored, "wake_request_id"), do: Map.put(map, :wake_request_id, stored["wake_request_id"]), else: map
    end)
    |> then(fn map ->
      if Map.has_key?(stored, "error"), do: Map.put(map, :error, stored["error"]), else: map
    end)
  end

  defp apply_completion!(room, task, handoff, claim, outcome, fidelity, body, room_ids) do
    seeded = Params.get(fidelity, :seeded_target_session_id)
    abort_error = Params.get(body, :error)
    completion_digest = completion_digest(outcome, fidelity, handoff.stop_proof, abort_error)

    Repo.update_all(
      from(h in "agent_switch_handoffs", where: h.id == type(^handoff.id, :binary_id)),
      set: [
        state: outcome,
        fidelity: fidelity,
        seeded_target_session_id: seeded,
        completion_body_sha256: completion_digest,
        completion_error: abort_error,
        updated_at: Clock.now()
      ]
    )

    WriterLock.clear_on_switch_complete!(claim)
    Enum.each(room_ids, &StateVersion.bump!/1)

    if outcome == "completed" do
      event =
        EventLog.append!(room, %{
          kind: "switch_receipt",
          author_kind: "system",
          payload: %{
            "switch_id" => handoff.switch_id,
            "worktree_id" => handoff.worktree_id,
            "from_run_id" => handoff.from_run_id,
            "to_agent_profile" => handoff.to_agent_profile,
            "stop_proof" => handoff.stop_proof,
            "fidelity" => fidelity
          }
        })

      wake_request =
        Admission.insert_request!(%{
          workroom_id: room.id,
          task_id: task.id,
          kind: "chat_turn",
          disposition: "wake",
          access_mode: "writer",
          target_agent_profile: handoff.to_agent_profile,
          cause_event_seq: event["seq"],
          epoch_id: room.epoch_id,
          seed_payload: %{
            "switch_id" => handoff.switch_id,
            "seeded_target_session_id" => seeded,
            "converted" => fidelity["converted"],
            "loaded" => fidelity["loaded"]
          }
        })

      %{
        switch_id: handoff.switch_id,
        state: "completed",
        fidelity: fidelity,
        event: event,
        wake_request_id: wake_request,
        replayed: false
      }
    else
      event =
        EventLog.system_notice!(room, %{
          "notice" => "agent_switch_aborted",
          "switch_id" => handoff.switch_id,
          "to_agent_profile" => handoff.to_agent_profile,
          "error" => abort_error
        })

      %{
        switch_id: handoff.switch_id,
        state: "aborted",
        fidelity: fidelity,
        error: abort_error,
        event: event,
        replayed: false
      }
    end
  end

  defp replay_completion!(locked, body) do
    incoming_digest =
      completion_digest(
        Params.get(body, :outcome),
        Params.get(body, :fidelity),
        Params.get(body, :stop_proof),
        Params.get(body, :error)
      )

    matches? =
      if is_binary(locked.completion_body_sha256) and
           byte_size(locked.completion_body_sha256) == byte_size(incoming_digest) do
        SymmetryControl.Accounts.Token.secure_compare(locked.completion_body_sha256, incoming_digest)
      else
        completion_digest(locked.state, locked.fidelity, locked.stop_proof, locked.completion_error) ==
          incoming_digest
      end

    if matches? do
      wake_request_id =
        if locked.state == "completed" do
          from(e in "execution_requests",
            where:
              e.task_id == type(^locked.task_id, :binary_id) and
                e.target_agent_profile == ^locked.to_agent_profile and
                fragment("?->>'switch_id' = ?", e.seed_payload, ^locked.switch_id),
            order_by: [desc: e.inserted_at],
            limit: 1,
            select: e.id
          )
          |> Repo.one()
          |> UUID.string()
        end

      %{
        switch_id: locked.switch_id,
        state: locked.state,
        fidelity: locked.fidelity,
        wake_request_id: wake_request_id,
        error: locked.completion_error,
        event: nil,
        replayed: true
      }
    else
      Repo.rollback(:idempotency_conflict)
    end
  end

  defp completion_digest(outcome, fidelity, stop_proof, error) do
    CanonicalJson.sha256(%{
      "outcome" => outcome,
      "fidelity" => fidelity,
      "stop_proof" => stop_proof,
      "error" => error
    })
  end

  defp replay_active_switch!(claim, run, to_profile) do
    switch_id = UUID.string(claim.active_switch_id)

    handoff =
      Repo.one(
        from(h in "agent_switch_handoffs",
          where: h.switch_id == type(^claim.active_switch_id, :binary_id),
          select: %{
            switch_id: h.switch_id,
            from_run_id: h.from_run_id,
            to_agent_profile: h.to_agent_profile,
            state: h.state
          }
        )
      )

    cond do
      is_nil(handoff) ->
        Repo.rollback(:switch_fence_lost)

      handoff.from_run_id != Ecto.UUID.dump!(run.id) or handoff.to_agent_profile != to_profile ->
        Repo.rollback(:switch_already_active)

      handoff.state in ["pending", "stop_proven"] ->
        %{switch_id: switch_id, state: handoff.state, event: nil, replayed: true}

      true ->
        Repo.rollback(:switch_already_active)
    end
  end

  defp fetch_handoff(switch_id) do
    case UUID.cast(switch_id) do
      {:ok, uuid} ->
        from(h in "agent_switch_handoffs",
          join: r in "runs",
          on: r.id == h.from_run_id,
          where: h.switch_id == type(^uuid, :binary_id),
          select: %{
            id: h.id,
            switch_id: h.switch_id,
            task_id: h.task_id,
            worktree_id: h.worktree_id,
            from_run_id: h.from_run_id,
            from_fence: h.from_fence,
            to_agent_profile: h.to_agent_profile,
            source_session_id: h.source_session_id,
            source_end_offset: h.source_end_offset,
            room_seq_cut: h.room_seq_cut,
            state: h.state,
            stop_proof: h.stop_proof,
            fidelity: h.fidelity,
            instance_id: r.instance_id
          }
        )
        |> Repo.one()
        |> normalize_handoff()

      :error ->
        nil
    end
  end

  defp lock_handoff!(switch_id) do
    from(h in "agent_switch_handoffs",
      join: r in "runs",
      on: r.id == h.from_run_id,
      where: h.switch_id == type(^switch_id, :binary_id),
      select: %{
        id: h.id,
        switch_id: h.switch_id,
        task_id: h.task_id,
        worktree_id: h.worktree_id,
        from_run_id: h.from_run_id,
        from_fence: h.from_fence,
        to_agent_profile: h.to_agent_profile,
        state: h.state,
        stop_proof: h.stop_proof,
        fidelity: h.fidelity,
        completion_body_sha256: h.completion_body_sha256,
        completion_error: h.completion_error,
        instance_id: r.instance_id,
        terminal_transition_id: r.terminal_transition_id
      },
      lock: "FOR UPDATE"
    )
    |> Repo.one()
    |> normalize_handoff()
  end

  defp normalize_handoff(nil), do: nil

  defp normalize_handoff(handoff) do
    handoff
    |> Map.update!(:id, &UUID.string/1)
    |> Map.update!(:switch_id, &UUID.string/1)
    |> Map.update!(:task_id, &UUID.string/1)
    |> Map.update!(:worktree_id, &UUID.string/1)
    |> Map.update!(:from_run_id, &UUID.string/1)
    |> Map.update!(:instance_id, &UUID.string/1)
  end

  defp valid_profile?(value), do: is_binary(value) and byte_size(value) in 1..128

  defp valid_seeded_session?(value), do: is_binary(value) and byte_size(value) in 1..256

  defp non_empty(value) when is_binary(value) and value != "", do: value
  defp non_empty(_value), do: nil

  defp normalize_fidelity(
         %{
           "converted" => converted,
           "installed" => installed,
           "loaded" => loaded,
           "resumed" => resumed,
           "seeded_target_session_id" => seeded,
           "losses" => losses
         } = fidelity
       )
       when is_boolean(converted) and is_boolean(installed) and is_boolean(loaded) do
    with true <- is_boolean(resumed) or is_nil(resumed),
         true <- is_nil(seeded) or is_binary(seeded),
         {:ok, normalized_losses} <- normalize_losses(losses) do
      {:ok, Map.put(fidelity, "losses", normalized_losses)}
    else
      _ -> :error
    end
  end

  defp normalize_fidelity(_value), do: :error

  defp normalize_losses(losses) when is_map(losses) do
    keys = [
      "encrypted_thinking_stripped",
      "role_flattened",
      "aborted_partial_tool",
      "truncated_tool_output",
      "fallback_constructed_context"
    ]

    if Enum.all?(Map.keys(losses), &(&1 in keys)) do
      Enum.reduce_while(keys, {:ok, %{}}, fn key, {:ok, acc} ->
        case Params.exact_integer(Map.get(losses, key), 0) do
          {:ok, int} when int <= 2_147_483_647 -> {:cont, {:ok, Map.put(acc, key, int)}}
          _ -> {:halt, :error}
        end
      end)
    else
      :error
    end
  end

  defp normalize_losses(_losses), do: :error
end
