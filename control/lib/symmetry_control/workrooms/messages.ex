defmodule SymmetryControl.Workrooms.Messages do
  @moduledoc """
  Transactional room messages, epoch assignment, and stale-reply holding.

  A human post starts one epoch, assigns exactly one disposition per initial target
  (`wake` XOR `steer`), and never spends agent-to-agent hop credits. An agent reply
  publishes only when its contiguous observed watermark equals the current room
  sequence; a stale reply becomes a sequenced `held_draft` with a bounded
  read-only reconciliation.
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Clock
  alias SymmetryControl.Execution.Fence
  alias SymmetryControl.Params
  alias SymmetryControl.Repo
  alias SymmetryControl.Runs
  alias SymmetryControl.Tasks
  alias SymmetryControl.UUID
  alias SymmetryControl.Workrooms.Admission
  alias SymmetryControl.Workrooms.Approvals
  alias SymmetryControl.Workrooms.Command
  alias SymmetryControl.Workrooms.EventLog
  alias SymmetryControl.Workrooms.Mentions
  alias SymmetryControl.Workrooms.Notify
  alias SymmetryControl.Workrooms.Query
  alias SymmetryControl.Workrooms.RoomAccess
  alias SymmetryControl.Workrooms.StateVersion
  alias SymmetryControl.Workrooms.Threads
  alias SymmetryControl.Workrooms.TurnReceipts

  @max_body_bytes 65_536
  @max_reconcile_attempts 2
  @readonly_profiles MapSet.new(["consultant", "reviewer", "opus-reviewer", "neon-reviewer", "security-reviewer"])

  @spec create(String.t(), map()) :: {:ok, map()} | {:error, term()}
  def create(project_id, attrs \\ %{}) do
    project = UUID.cast!(project_id)
    max_hops = attrs |> Params.get(:max_agent_hops, 3) |> normalize_hops()

    room =
      "workrooms"
      |> Repo.insert_all(
        [
          %{
            project_id: Ecto.UUID.dump!(project),
            task_id: UUID.dump(Params.get(attrs, :task_id)),
            max_agent_hops: max_hops,
            agent_hops_remaining: max_hops,
            default_agent_profile: Params.get(attrs, :default_agent_profile)
          }
        ],
        returning: [:id]
      )
      |> elem(1)
      |> hd()

    {:ok, Query.fetch_room!(UUID.string(room.id))}
  rescue
    Ecto.ConstraintError -> {:error, :invalid_workroom}
  end

  @spec promote(String.t(), Credential.t(), map()) :: {:ok, map()} | {:error, term()}
  def promote(workroom_id, credential, attrs \\ %{})

  def promote(workroom_id, %Credential{kind: :user_session} = credential, attrs) do
    title = Params.get(attrs, :title, "Promoted workroom")
    contract = Params.get(attrs, :contract, "")

    result =
      Repo.transaction(fn ->
        room = Command.lock_room!(workroom_id)
        RoomAccess.authorize_room_member!(room, credential)

        if room.task_id do
          %{replayed: true, workroom: room, task_id: room.task_id}
        else
          %{task: task, event: event} =
            Tasks.create!(:promotion, %{
              project_id: room.project_id,
              title: title,
              contract: contract,
              driver_user_id: credential.user_id,
              author_user_id: credential.user_id,
              workroom: {:attach, room.id},
              event: fn task, _workroom ->
                %{
                  kind: "system_notice",
                  author_kind: "system",
                  payload: %{
                    "notice" => "promoted_to_task",
                    "task_id" => task.id,
                    "contract_revision" => task.current_contract_rev
                  }
                }
              end
            })

          StateVersion.bump!(room.id)
          %{replayed: false, workroom: Query.fetch_room!(room.id), task_id: task.id, event: event}
        end
      end)

    with {:ok, receipt} <- result do
      if Map.get(receipt, :event), do: Notify.event(receipt.event)
      Notify.room_state(receipt.workroom.id)
      {:ok, receipt}
    end
  rescue
    Ecto.ConstraintError -> {:error, :promotion_conflict}
  end

  def promote(_workroom_id, _credential, _attrs), do: {:error, :unauthorized_credential_class}

  @spec post_message(String.t(), Credential.t(), map()) :: {:ok, map()} | {:error, term()}
  def post_message(workroom_id, credential, attrs) do
    if credential.kind == :user_session do
      do_post_message(workroom_id, credential, attrs, true)
    else
      {:error, :unauthorized_credential_class}
    end
  end

  @doc """
  Internal automation/system post entry point (starts an automation epoch with 0 agent hops).
  """
  @spec post_system_message(String.t(), map()) :: {:ok, map()} | {:error, term()}
  def post_system_message(workroom_id, attrs) do
    do_post_message(workroom_id, %Credential{kind: :system, user_id: nil}, attrs, false)
  end

  defp do_post_message(workroom_id, credential, attrs, human?) do
    with {:ok, body} <- validate_body(Params.get(attrs, :body)),
         {:ok, client_msg_id} <- validate_client_msg_id(Params.get(attrs, :client_msg_id)) do
      author_kind = if human?, do: "user", else: "system"
      author_user_id = credential.user_id
      thread_input = Params.get(attrs, :thread_id)
      readonly_targets = attrs |> Params.get(:readonly_targets, []) |> List.wrap() |> MapSet.new()
      sorted_readonly_targets = readonly_targets |> MapSet.to_list() |> Enum.sort()

      cmd_attrs = %{
        actor_user_id: author_user_id,
        client_command_id: if(human?, do: client_msg_id),
        digest: %{
          "body" => body,
          "thread_id" => thread_input,
          "client_msg_id" => client_msg_id,
          "readonly_targets" => sorted_readonly_targets
        }
      }

      {:workroom, workroom_id}
      |> Command.run(
        credential,
        "post_message",
        cmd_attrs,
        fn ctx ->
          if human?, do: RoomAccess.authorize_room_member!(ctx.room, credential)
          :ok
        end,
        fn ctx ->
          apply_post_message(
            ctx.room,
            credential,
            author_kind,
            author_user_id,
            body,
            client_msg_id,
            thread_input,
            readonly_targets,
            human?
          )
        end
      )
      |> case do
        {:ok, stored} -> {:ok, post_message_receipt(stored, client_msg_id)}
        {:error, reason} -> {:error, reason}
      end
    end
  end

  defp apply_post_message(
         room,
         credential,
         author_kind,
         author_user_id,
         body,
         client_msg_id,
         thread_input,
         readonly_targets,
         human?
       ) do
    thread_id = Threads.validate_thread!(room, thread_input)

    case existing_event_by_client_msg_id(room.id, author_user_id, client_msg_id) do
      %{seq: seq, event: stored_event} ->
        stored = %{
          "seq" => seq,
          "event_id" => stored_event["id"],
          "dispositions" => get_in(stored_event, ["payload", "dispositions"]) || %{},
          "room_seq" => seq,
          "epoch_id" => room.epoch_id
        }

        {:replay_store, stored, stored, []}

      nil ->
        mentions = Mentions.extract(body)
        targets = targets(human?, thread_id, mentions, room, body)
        epoch_id = room.epoch_id + 1
        hops = if human?, do: room.max_agent_hops, else: 0
        epoch_kind = if human?, do: "human", else: "automation"

        Repo.update_all(
          from(w in "workrooms", where: w.id == type(^room.id, :binary_id) and w.room_seq == ^room.room_seq),
          set: [
            epoch_id: epoch_id,
            epoch_kind: epoch_kind,
            agent_hops_remaining: hops,
            updated_at: Clock.now()
          ]
        )

        next_seq = room.room_seq + 1

        {dispositions, commands} =
          Enum.reduce(targets, {%{}, []}, fn target, {dispositions, commands} ->
            mode = target_access_mode(target, readonly_targets)
            {disposition, command} = dispatch_target!(room, next_seq, target, mode, body, epoch_id, credential)
            command = if command, do: [command | commands], else: commands
            {Map.put(dispositions, target, disposition), command}
          end)

        payload = %{
          "body" => body,
          "mentions" => mentions,
          "dispositions" => dispositions,
          "origin" => if(human?, do: "human", else: "automation")
        }

        event =
          EventLog.append!(%{room | epoch_id: epoch_id, epoch_kind: epoch_kind}, %{
            kind: "message",
            thread_id: thread_id,
            client_msg_id: client_msg_id,
            author_kind: author_kind,
            author_user_id: author_user_id,
            payload: payload
          })

        notified_followers =
          if thread_id, do: Threads.notify_followers!(room.id, thread_id, event["seq"], author_user_id), else: []

        event =
          if notified_followers == [] do
            event
          else
            updated_payload = Map.put(event["payload"], "notified_user_ids", notified_followers)

            Repo.update_all(
              from(e in "room_events",
                where: e.workroom_id == type(^room.id, :binary_id) and e.seq == ^event["seq"]
              ),
              set: [payload: updated_payload]
            )

            Map.put(event, "payload", updated_payload)
          end

        stored = %{
          "seq" => event["seq"],
          "event_id" => event["id"],
          "dispositions" => dispositions,
          "room_seq" => event["seq"],
          "epoch_id" => epoch_id
        }

        ordered_commands = Enum.reverse(commands)

        receipt =
          Map.merge(stored, %{
            "event" => event,
            "commands" => ordered_commands,
            "room_id" => room.id,
            "notified_user_ids" => notified_followers
          })

        notifications = [{:event, event} | Enum.map(ordered_commands, &{:run_command, room.id, &1})]
        {:store, stored, receipt, notifications}
    end
  end

  defp post_message_receipt(stored, client_msg_id) do
    replayed = stored["replayed"] == true

    base = %{
      replayed: replayed,
      event: if(replayed, do: nil, else: stored["event"]),
      seq: stored["seq"],
      event_id: stored["event_id"],
      client_msg_id: client_msg_id,
      dispositions: stored["dispositions"] || %{},
      room_seq: stored["room_seq"] || stored["seq"],
      epoch_id: stored["epoch_id"]
    }

    if replayed do
      base
    else
      Map.merge(base, %{
        commands: stored["commands"] || [],
        room_id: stored["room_id"],
        notified_user_ids: stored["notified_user_ids"] || []
      })
    end
  end

  @spec publish_reply(String.t(), String.t(), Credential.t(), map()) :: {:ok, map()} | {:error, term()}
  def publish_reply(workroom_id, run_id, credential, attrs) do
    with {:ok, body} <- validate_body(Params.get(attrs, :body)),
         {:ok, turn_id} <- validate_turn_id(Params.get(attrs, :turn_id)) do
      request_digest = TurnReceipts.publish_digest(workroom_id, attrs)

      result =
        Repo.transaction(fn ->
          # Canonical lock ordering: task -> room -> run -> request -> lease -> approval.
          fence = Fence.lock_and_verify!(run_id, credential, attrs, window: :none)
          room = fence.room
          run = fence.run
          request = fence.request

          if request.workroom_id != UUID.cast!(workroom_id) do
            Repo.rollback(:workroom_mismatch)
          end

          receipt_row = TurnReceipts.lock(run.id, turn_id)

          if receipt_row && is_map(receipt_row.publish_receipt) do
            if not TurnReceipts.digest_matches?(receipt_row.publish_request_sha256, request_digest) do
              Repo.rollback(:idempotency_conflict)
            end

            {:replay, TurnReceipts.publish_response(receipt_row.publish_receipt)}
          else
            Fence.verify_lease_window!(fence, :live)

            if run.active_turn_id != turn_id do
              Repo.rollback(:turn_not_active)
            end

            # Authoritative freshness comes strictly from the locked runs.observed_room_seq column,
            # never from caller-supplied observed_room_seq.
            if run.observed_room_seq != room.room_seq do
              Repo.rollback({:stale_room_seq, room.room_seq})
            end

            trimmed = String.trim(body)
            mutation_evidence = evaluate_mutation_evidence(request.access_mode, attrs)
            silence_intent = Params.get(attrs, :silence_intent) == true
            observed_session = valid_observed_native_session(Params.get(attrs, :observed_native_session_id))

            receipt =
              cond do
                trimmed == "NO_REPLY" and mutation_evidence.clean_proven and not mutation_evidence.mutated ->
                  Runs.update!(run.id,
                    active_turn_id: nil,
                    active_turn_steer_mode: nil,
                    last_turn_id: turn_id,
                    observed_native_session_id: observed_session
                  )

                  approval_events = Approvals.expire_for_run!(room, run.id)
                  final_seq = last_seq(approval_events, room.room_seq)
                  StateVersion.bump!(room.id)

                  %{
                    silent: true,
                    event: nil,
                    seq: nil,
                    wakeups: [],
                    notice: nil,
                    approval_events: approval_events,
                    room_seq: final_seq,
                    agent_hops_remaining: room.agent_hops_remaining,
                    room_id: room.id,
                    run_id: run.id,
                    turn_id: turn_id
                  }

                trimmed == "NO_REPLY" or
                    (silence_intent and request.access_mode == "writer" and mutation_evidence.mutated) ->
                  {notice_kind, receipt_body, evidence_verified} =
                    if request.access_mode == "writer" do
                      {
                        "writer_no_reply_mutation_receipt",
                        writer_mutation_receipt_body(request.target_agent_profile, mutation_evidence, trimmed),
                        mutation_evidence.clean_proven or mutation_evidence.mutated
                      }
                    else
                      {
                        "readonly_no_reply_unverified_evidence",
                        "[System] #{request.target_agent_profile} completed readonly turn without verified clean provider evidence",
                        false
                      }
                    end

                  notice_payload =
                    maybe_put_failure_outcome(
                      %{
                        "notice" => notice_kind,
                        "agent_profile" => request.target_agent_profile,
                        "mutated_files" => mutation_evidence.mutated_files,
                        "head_changed" => mutation_evidence.head_changed,
                        "mutating_tools" => mutation_evidence.mutating_tools,
                        "evidence_verified" => evidence_verified,
                        "body" => receipt_body
                      },
                      trimmed
                    )

                  event =
                    EventLog.append!(room, %{
                      kind: "system_notice",
                      author_kind: "system",
                      source_run_id: run.id,
                      source_turn_id: turn_id,
                      payload: notice_payload
                    })

                  Runs.update!(run.id,
                    active_turn_id: nil,
                    active_turn_steer_mode: nil,
                    last_turn_id: turn_id,
                    observed_native_session_id: observed_session
                  )

                  approval_events = Approvals.expire_for_run!(%{room | room_seq: event["seq"]}, run.id)
                  final_seq = last_seq(approval_events, event["seq"])
                  StateVersion.bump!(room.id)

                  %{
                    silent: false,
                    event: event,
                    seq: event["seq"],
                    wakeups: [],
                    notice: nil,
                    approval_events: approval_events,
                    room_seq: final_seq,
                    agent_hops_remaining: room.agent_hops_remaining,
                    room_id: room.id,
                    run_id: run.id,
                    turn_id: turn_id
                  }

                true ->
                  thread_id = Threads.validate_thread!(room, Params.get(attrs, :thread_id))
                  mentions = Mentions.extract(body)

                  event =
                    append_agent_message!(room, run, request, turn_id, body, mentions, thread_id)

                  # Keep observed_room_seq at S - 1 (the pre-publication causal watermark)
                  # so invariant I3 (observed_room_seq == S - 1) holds on the durable row.
                  Runs.update!(run.id,
                    active_turn_id: nil,
                    active_turn_steer_mode: nil,
                    last_turn_id: turn_id,
                    observed_native_session_id: observed_session
                  )

                  {wakeups, notice, hops} = spend_hops!(room, run, request, event, mentions, attrs)
                  seq_after_notice = (notice && notice["seq"]) || event["seq"]
                  approval_events = Approvals.expire_for_run!(%{room | room_seq: seq_after_notice}, run.id)
                  final_seq = last_seq(approval_events, seq_after_notice)
                  StateVersion.bump!(room.id)

                  %{
                    silent: false,
                    event: event,
                    seq: event["seq"],
                    wakeups: wakeups,
                    notice: notice,
                    approval_events: approval_events,
                    room_seq: final_seq,
                    agent_hops_remaining: hops,
                    room_id: room.id,
                    run_id: run.id,
                    turn_id: turn_id
                  }
              end

            TurnReceipts.close_published!(receipt_row, run.id, turn_id, request_digest, receipt)
            {:new, receipt}
          end
        end)

      case result do
        {:ok, {:replay, receipt}} ->
          {:ok, receipt}

        {:ok, {:new, receipt}} ->
          terminal_events =
            Enum.reject([receipt.event, receipt.notice] ++ Map.get(receipt, :approval_events, []), &is_nil/1)

          turn_outcome = if receipt.silent, do: "no_reply", else: "completed"

          Notify.events(terminal_events)
          Notify.turn_ended(receipt.room_id, receipt.run_id, receipt.turn_id, turn_outcome)
          Notify.invalidate_previews(receipt.room_id, %{run_id: receipt.run_id, turn_id: receipt.turn_id})
          Notify.room_state(receipt.room_id)
          {:ok, Map.drop(receipt, [:room_id, :run_id, :turn_id, :approval_events])}

        {:error, reason} ->
          {:error, reason}
      end
    end
  end

  @spec hold_stale_reply(String.t(), String.t(), Credential.t(), map()) :: {:ok, map()} | {:error, term()}
  def hold_stale_reply(workroom_id, run_id, credential, attrs) do
    with {:ok, body} <- validate_body(Params.get(attrs, :body)),
         {:ok, turn_id} <- validate_turn_id(Params.get(attrs, :turn_id)) do
      request_digest = TurnReceipts.hold_digest(workroom_id, attrs)

      result =
        Repo.transaction(fn ->
          # Canonical lock ordering: task -> room -> run -> request -> lease -> approval.
          fence = Fence.lock_and_verify!(run_id, credential, attrs, window: :none)
          room = fence.room
          run = fence.run
          request = fence.request

          if request.workroom_id != UUID.cast!(workroom_id), do: Repo.rollback(:workroom_mismatch)
          receipt_row = TurnReceipts.lock(run.id, turn_id)

          if receipt_row && is_map(receipt_row.hold_receipt) do
            if not TurnReceipts.digest_matches?(receipt_row.hold_request_sha256, request_digest) do
              Repo.rollback(:idempotency_conflict)
            end

            {:replay, TurnReceipts.hold_response(receipt_row.hold_receipt)}
          else
            Fence.verify_lease_window!(fence, :live)
            if run.observed_room_seq >= room.room_seq, do: Repo.rollback(:reply_not_stale)

            existing = existing_held(run.id, turn_id)

            if existing do
              {:legacy_replay,
               %{
                 replayed: true,
                 event: nil,
                 seq: existing.event_seq,
                 state: existing.state,
                 reconcile_request_id: nil
               }}
            else
              # P1-04: First acceptance MUST be fenced to the live active turn so an arbitrary
              # turn_id can never append a stale draft or clear a real active turn.
              if run.active_turn_id != turn_id do
                Repo.rollback(:turn_not_active)
              end

              observed_session = valid_observed_native_session(Params.get(attrs, :observed_native_session_id))

              event =
                EventLog.append!(room, %{
                  kind: "held_draft",
                  author_kind: "agent",
                  author_agent_profile: request.target_agent_profile,
                  source_run_id: run.id,
                  source_turn_id: turn_id,
                  payload: %{
                    "body" => body,
                    "observed_room_seq" => run.observed_room_seq,
                    "room_seq" => room.room_seq,
                    "turn_id" => turn_id
                  }
                })

              root_id = request.root_request_id || request.id
              attempt = reconcile_attempts(root_id)
              missed_from = run.observed_room_seq + 1
              missed_to = room.room_seq

              missed_payload = %{
                "from_seq" => missed_from,
                "to_seq" => missed_to,
                "held_event_seq" => event["seq"],
                "diff_summary" => Params.get(attrs, :workspace_display)
              }

              {held_state, reconcile_request_id, attempt} =
                if attempt < @max_reconcile_attempts do
                  attempt = attempt + 1

                  request_id =
                    Admission.insert_request!(%{
                      workroom_id: room.id,
                      task_id: room.task_id,
                      root_request_id: root_id,
                      kind: "reconcile_draft",
                      disposition: "wake",
                      access_mode: "readonly",
                      target_agent_profile: request.target_agent_profile,
                      cause_event_seq: event["seq"],
                      epoch_id: request.epoch_id,
                      reconcile_attempt: attempt,
                      seed_payload: missed_payload
                    })

                  {"reconciling", request_id, attempt}
                else
                  {"held_for_human", nil, attempt}
                end

              Repo.insert_all("held_drafts", [
                %{
                  workroom_id: Ecto.UUID.dump!(room.id),
                  run_id: Ecto.UUID.dump!(run.id),
                  turn_id: turn_id,
                  source_room_seq: run.observed_room_seq,
                  event_seq: event["seq"],
                  root_request_id: UUID.dump(root_id),
                  reconcile_attempt: attempt,
                  state: held_state,
                  missed_events: missed_payload,
                  workspace_display: Params.get(attrs, :workspace_display)
                }
              ])

              Runs.update!(run.id,
                observed_room_seq: run.observed_room_seq,
                active_turn_id: nil,
                active_turn_steer_mode: nil,
                last_turn_id: turn_id,
                observed_native_session_id: observed_session
              )

              # P1-08: Expire any pending approvals when the turn finalizes via held_draft.
              approval_events = Approvals.expire_for_run!(%{room | room_seq: event["seq"]}, run.id)
              StateVersion.bump!(room.id)

              receipt = %{
                event: event,
                seq: event["seq"],
                state: held_state,
                reconcile_request_id: reconcile_request_id,
                attempt: attempt,
                approval_events: approval_events,
                room_id: room.id,
                run_id: run.id,
                turn_id: turn_id
              }

              TurnReceipts.close_held!(receipt_row, run.id, turn_id, request_digest, receipt)
              {:new, receipt}
            end
          end
        end)

      case result do
        {:ok, {:replay, receipt}} ->
          {:ok, receipt}

        {:ok, {:legacy_replay, receipt}} ->
          {:ok, receipt}

        {:ok, {:new, receipt}} ->
          terminal_events =
            Enum.reject([receipt.event] ++ Map.get(receipt, :approval_events, []), &is_nil/1)

          Notify.events(terminal_events)
          Notify.invalidate_previews(receipt.room_id, %{run_id: receipt.run_id, turn_id: receipt.turn_id})
          Notify.room_state(receipt.room_id)
          {:ok, Map.drop(receipt, [:room_id, :run_id, :turn_id, :approval_events])}

        {:error, reason} ->
          {:error, reason}
      end
    end
  end

  defp append_agent_message!(room, run, request, turn_id, body, mentions, thread_id) do
    payload =
      %{
        "body" => body,
        "mentions" => mentions,
        "mode" => request.access_mode
      }

    EventLog.append!(room, %{
      kind: "message",
      thread_id: thread_id,
      author_kind: "agent",
      author_agent_profile: request.target_agent_profile,
      source_run_id: run.id,
      source_turn_id: turn_id,
      payload: payload
    })
  end

  # P1-R10-01 & P2-05: Accept only strictly shaped provider session identifiers
  # (never arbitrary prose, whitespace, or secret-like payloads) on durable settlement records.
  defp valid_observed_native_session(val) when is_binary(val) do
    trimmed = String.trim(val)

    if Regex.match?(~r/^[A-Za-z0-9._:-]{1,128}$/, trimmed) do
      trimmed
    end
  end

  defp valid_observed_native_session(_), do: nil

  defp spend_hops!(room, run, request, event, mentions, attrs) do
    targets = Enum.reject(mentions, &(&1 == request.target_agent_profile))

    if run.epoch_id != room.epoch_id or targets == [] do
      {[], nil, room.agent_hops_remaining}
    else
      readonly_targets = attrs |> Params.get(:readonly_targets, []) |> List.wrap() |> MapSet.new()

      {wakeups, remaining, skipped} =
        Enum.reduce(targets, {[], room.agent_hops_remaining, []}, fn target, {wakeups, hops, skipped} ->
          if hops > 0 do
            request_id =
              Admission.insert_request!(%{
                workroom_id: room.id,
                task_id: room.task_id,
                kind: "chat_turn",
                disposition: "wake",
                access_mode: target_access_mode(target, readonly_targets),
                target_agent_profile: target,
                cause_event_seq: event["seq"],
                epoch_id: room.epoch_id,
                reconcile_attempt: Params.get(attrs, :reconcile_attempt, 0)
              })

            {[%{target: target, request_id: request_id} | wakeups], hops - 1, skipped}
          else
            {wakeups, hops, [target | skipped]}
          end
        end)

      Repo.update_all(
        from(w in "workrooms", where: w.id == type(^room.id, :binary_id)),
        set: [agent_hops_remaining: remaining, updated_at: Clock.now()]
      )

      notice =
        if skipped != [] do
          EventLog.append!(%{room | room_seq: event["seq"]}, %{
            kind: "system_notice",
            author_kind: "system",
            payload: %{"notice" => "agent_hop_budget_exhausted", "skipped_targets" => Enum.reverse(skipped)}
          })
        end

      {Enum.reverse(wakeups), notice, remaining}
    end
  end

  defp dispatch_target!(room, event_seq, target, access_mode, body, epoch_id, credential) do
    case Query.active_writer_run(room, target) do
      %{id: run_id, active_turn_id: active_turn_id, active_turn_steer_mode: "native_mid_turn"}
      when access_mode == "writer" ->
        Admission.insert_request!(%{
          workroom_id: room.id,
          task_id: room.task_id,
          kind: "chat_turn",
          disposition: "steer",
          access_mode: "writer",
          target_agent_profile: target,
          cause_event_seq: event_seq,
          epoch_id: epoch_id,
          state: "pending"
        })

        command =
          Command.insert_run_command!(run_id, "steer",
            covered_room_seq: event_seq,
            target_turn_id: active_turn_id,
            payload: %{
              "body" => body,
              "target_agent_profile" => target,
              "target_turn_id" => active_turn_id,
              "source_event_seq" => event_seq,
              "relayed_by_user_id" => credential.user_id
            }
          )

        {"steer", command}

      _idle_or_unsupported ->
        Admission.insert_request!(%{
          workroom_id: room.id,
          task_id: room.task_id,
          kind: "chat_turn",
          disposition: "wake",
          access_mode: access_mode,
          target_agent_profile: target,
          cause_event_seq: event_seq,
          epoch_id: epoch_id,
          state: "pending"
        })

        {"wake", nil}
    end
  end

  defp targets(false, _thread_id, _mentions, _room, _body), do: []

  defp targets(true, thread_id, mentions, room, body) do
    cond do
      mentions != [] -> mentions
      not is_nil(thread_id) -> []
      String.starts_with?(String.trim_leading(body), "[discuss]") -> []
      is_binary(room.default_agent_profile) -> [room.default_agent_profile]
      true -> []
    end
  end

  defp target_access_mode(target, readonly_targets) do
    if MapSet.member?(readonly_targets, target) or MapSet.member?(@readonly_profiles, target) do
      "readonly"
    else
      "writer"
    end
  end

  defp evaluate_mutation_evidence(access_mode, attrs) do
    before_head = Params.get(attrs, :before_head)
    after_head = Params.get(attrs, :after_head)
    before_status = Params.get(attrs, :before_status_sha256)
    after_status = Params.get(attrs, :after_status_sha256)
    before_content = Params.get(attrs, :before_content_sha256)
    after_content = Params.get(attrs, :after_content_sha256)
    raw_tools = Params.get(attrs, :mutating_tools)
    tools_observed = is_list(raw_tools) and Enum.all?(raw_tools, &is_binary/1)
    mutating_tools = if tools_observed, do: raw_tools, else: []
    evidence_source = Params.get(attrs, :mutation_evidence_status)
    mutated_files = extract_mutated_file_count(attrs)

    head_changed = is_binary(before_head) and is_binary(after_head) and before_head != after_head
    status_changed = is_binary(before_status) and is_binary(after_status) and before_status != after_status
    content_changed = is_binary(before_content) and is_binary(after_content) and before_content != after_content
    evidence_unavailable = evidence_source in ["unknown", "unreadable", "missing", "unavailable"]

    has_head_proof = valid_git_oid?(before_head) and valid_git_oid?(after_head)
    has_status_proof = valid_sha256?(before_status) and valid_sha256?(after_status)
    has_content_proof = valid_sha256?(before_content) and valid_sha256?(after_content)

    mutated = mutated_files > 0 or head_changed or status_changed or content_changed or mutating_tools != []

    # P1-11: Distinguish unknown/missing/unreadable mutation evidence from measured zero!
    # Silent NO_REPLY on a writer run requires explicit daemon-observed before/after HEAD,
    # worktree content digest (detecting edits to already-dirty files), status digest, AND
    # an explicitly observed empty mutating_tools list with no unavailable marker.
    # Silent NO_REPLY on a readonly run ALSO requires `mutation_evidence_status == "observed"`
    # (no failed/unobserved provider stream) and no detected mutations!
    clean_proven =
      if access_mode == "writer" do
        has_head_proof and has_status_proof and has_content_proof and tools_observed and
          not evidence_unavailable and not mutated
      else
        evidence_source == "observed" and not mutated
      end

    %{
      mutated: mutated,
      clean_proven: clean_proven,
      mutated_files: mutated_files,
      head_changed: head_changed,
      content_changed: content_changed,
      mutating_tools: mutating_tools
    }
  end

  defp valid_git_oid?(value) when is_binary(value), do: Regex.match?(~r/^[0-9a-f]{40}([0-9a-f]{24})?$/, value)
  defp valid_git_oid?(_), do: false

  defp valid_sha256?(value) when is_binary(value), do: Regex.match?(~r/^[0-9a-f]{64}$/, value)
  defp valid_sha256?(_), do: false

  defp extract_mutated_file_count(attrs) do
    cond do
      is_integer(Params.get(attrs, :mutated_files)) and Params.get(attrs, :mutated_files) > 0 ->
        Params.get(attrs, :mutated_files)

      is_list(Params.get(attrs, :mutated_paths)) ->
        length(Params.get(attrs, :mutated_paths))

      is_map(Params.get(attrs, :workspace_display)) ->
        changed =
          get_in(Params.get(attrs, :workspace_display), ["changed_paths"]) ||
            get_in(Params.get(attrs, :workspace_display), [:changed_paths]) || 0

        if is_integer(changed) and changed > 0, do: changed, else: 0

      true ->
        0
    end
  end

  defp writer_mutation_receipt_body(profile, evidence, trimmed_body) do
    base =
      cond do
        evidence.mutated_files > 0 ->
          "[System] #{profile} modified #{evidence.mutated_files} #{if evidence.mutated_files == 1, do: "file", else: "files"} without prose comment"

        evidence.head_changed ->
          "[System] #{profile} updated Git HEAD without prose comment"

        evidence.content_changed ->
          "[System] #{profile} modified worktree file contents without prose comment"

        evidence.mutating_tools != [] ->
          "[System] #{profile} invoked mutating tools (#{Enum.join(evidence.mutating_tools, ", ")}) without prose comment"

        true ->
          "[System] #{profile} completed writer turn without prose comment (worktree mutation evidence unverified)"
      end

    if trimmed_body == "NO_REPLY", do: base, else: "#{base} (#{trimmed_body})"
  end

  defp maybe_put_failure_outcome(payload, "NO_REPLY"), do: payload
  defp maybe_put_failure_outcome(payload, outcome), do: Map.put(payload, "failure_outcome", outcome)

  defp last_seq([], fallback), do: fallback
  defp last_seq(events, fallback), do: get_in(List.last(events), ["seq"]) || fallback

  defp existing_event_by_client_msg_id(_room_id, nil, _client_msg_id), do: nil

  defp existing_event_by_client_msg_id(room_id, user_id, client_msg_id) do
    from(e in "room_events",
      where:
        e.workroom_id == type(^room_id, :binary_id) and e.author_user_id == type(^user_id, :binary_id) and
          e.client_msg_id == ^client_msg_id,
      select: %{id: e.id, seq: e.seq, payload: e.payload}
    )
    |> Repo.one()
    |> case do
      nil -> nil
      row -> %{seq: row.seq, event: %{"id" => UUID.string(row.id), "payload" => row.payload}}
    end
  end

  defp existing_held(run_id, turn_id) do
    Repo.one(
      from(h in "held_drafts",
        where: h.run_id == type(^UUID.cast!(run_id), :binary_id) and h.turn_id == ^turn_id,
        select: %{event_seq: h.event_seq, state: h.state}
      )
    )
  end

  defp reconcile_attempts(root_request_id) do
    from(e in "execution_requests",
      where:
        e.root_request_id == type(^UUID.cast!(root_request_id), :binary_id) and
          e.kind == "reconcile_draft",
      select: count(e.id)
    )
    |> Repo.one()
    |> Kernel.||(0)
  end

  defp validate_body(body) when is_binary(body) and byte_size(body) > 0 and byte_size(body) <= @max_body_bytes,
    do: {:ok, body}

  defp validate_body(_body), do: {:error, :invalid_body}

  defp validate_client_msg_id(value) when is_binary(value) and byte_size(value) in 1..128, do: {:ok, value}
  defp validate_client_msg_id(_value), do: {:error, :invalid_client_msg_id}

  defp validate_turn_id(value) when is_binary(value) and byte_size(value) in 1..256, do: {:ok, value}
  defp validate_turn_id(_value), do: {:error, :invalid_turn_id}

  defp normalize_hops(value) when is_integer(value) and value in 0..8, do: value
  defp normalize_hops(_value), do: 3
end
