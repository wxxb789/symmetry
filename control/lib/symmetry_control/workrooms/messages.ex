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
  alias SymmetryControl.CanonicalJson
  alias SymmetryControl.Repo
  alias SymmetryControl.Workrooms.Approvals
  alias SymmetryControl.Workrooms.ChunkTracker
  alias SymmetryControl.Workrooms.Commands
  alias SymmetryControl.Workrooms.EventLog
  alias SymmetryControl.Workrooms.Mentions
  alias SymmetryControl.Workrooms.Query
  alias SymmetryControl.Workrooms.Support
  alias SymmetryControl.Workrooms.Threads

  @max_body_bytes 65_536
  @max_reconcile_attempts 2
  @readonly_profiles MapSet.new(["consultant", "reviewer", "opus-reviewer", "neon-reviewer", "security-reviewer"])

  @spec create(String.t(), map()) :: {:ok, map()} | {:error, term()}
  def create(project_id, attrs \\ %{}) do
    project = Support.uuid!(project_id)
    max_hops = attrs |> Support.attr(:max_agent_hops, 3) |> normalize_hops()

    room =
      "workrooms"
      |> Repo.insert_all(
        [
          %{
            project_id: Ecto.UUID.dump!(project),
            task_id: Support.dump_uuid(Support.attr(attrs, :task_id)),
            max_agent_hops: max_hops,
            agent_hops_remaining: max_hops,
            default_agent_profile: Support.attr(attrs, :default_agent_profile)
          }
        ],
        returning: [:id]
      )
      |> elem(1)
      |> hd()

    {:ok, Support.fetch_room!(Support.uuid_string(room.id))}
  rescue
    Ecto.ConstraintError -> {:error, :invalid_workroom}
  end

  @spec promote(String.t(), Credential.t(), map()) :: {:ok, map()} | {:error, term()}
  def promote(workroom_id, credential, attrs \\ %{}) do
    Support.authorize_human!(credential)
    title = Support.attr(attrs, :title, "Promoted workroom")
    contract = Support.attr(attrs, :contract, "")

    result =
      Repo.transaction(fn ->
        room = Support.lock_room!(workroom_id)

        if room.task_id do
          %{replayed: true, workroom: room, task_id: room.task_id}
        else
          project_uuid = Support.uuid!(room.project_id)

          project =
            Repo.one(
              from(p in "projects",
                where: p.id == type(^project_uuid, :binary_id),
                select: %{id: p.id},
                lock: "FOR UPDATE"
              )
            )

          if is_nil(project), do: Repo.rollback(:project_not_found)

          number =
            from(t in "tasks",
              where: t.project_id == type(^project_uuid, :binary_id),
              select: max(t.number)
            )
            |> Repo.one()
            |> Kernel.||(0)
            |> Kernel.+(1)

          task_id = Ecto.UUID.generate()

          Repo.insert_all("tasks", [
            %{
              id: Ecto.UUID.dump!(task_id),
              project_id: Ecto.UUID.dump!(room.project_id),
              number: number,
              title: title,
              driver_user_id: Ecto.UUID.dump!(credential.user_id),
              state: "open",
              execution_mode: "interactive"
            }
          ])

          Repo.insert_all("task_contract_revisions", [
            %{
              task_id: Ecto.UUID.dump!(task_id),
              revision: 1,
              body: contract,
              authored_by_user_id: Ecto.UUID.dump!(credential.user_id)
            }
          ])

          Repo.update_all(
            from(w in "workrooms", where: w.id == type(^room.id, :binary_id)),
            set: [task_id: Ecto.UUID.dump!(task_id), updated_at: Support.now()]
          )

          event =
            EventLog.system_notice!(room, %{
              "notice" => "promoted_to_task",
              "task_id" => task_id,
              "contract_revision" => 1
            })

          %{replayed: false, workroom: Support.fetch_room!(room.id), task_id: task_id, event: event}
        end
      end)

    with {:ok, receipt} <- result do
      if Map.get(receipt, :event), do: EventLog.broadcast(receipt.event)
      {:ok, receipt}
    end
  rescue
    Ecto.ConstraintError -> {:error, :promotion_conflict}
  end

  defdelegate open_thread(workroom_id, credential, attrs), to: Threads
  defdelegate subscribe_thread(workroom_id, thread_id, credential), to: Threads
  defdelegate summarize_thread(workroom_id, thread_id, credential, attrs), to: Threads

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
    with {:ok, body} <- validate_body(Support.attr(attrs, :body)),
         {:ok, client_msg_id} <- validate_client_msg_id(Support.attr(attrs, :client_msg_id)) do
      author_kind = if human?, do: "user", else: "system"
      author_user_id = credential.user_id
      thread_input = Support.attr(attrs, :thread_id)
      readonly_targets = attrs |> Support.attr(:readonly_targets, []) |> List.wrap() |> MapSet.new()
      sorted_readonly_targets = readonly_targets |> MapSet.to_list() |> Enum.sort()

      req_digest =
        CanonicalJson.sha256(%{
          "body" => body,
          "thread_id" => thread_input,
          "client_msg_id" => client_msg_id,
          "readonly_targets" => sorted_readonly_targets
        })

      result =
        Repo.transaction(fn ->
          {_task, room} = Support.lock_task_and_room!(workroom_id)
          if human?, do: Support.authorize_room_member!(room, credential)
          thread_id = Threads.validate_thread!(room, thread_input)

          case existing_message(room.id, author_user_id, client_msg_id, req_digest) do
            :conflict ->
              Repo.rollback(:idempotency_conflict)

            %{seq: seq, event: stored_event, receipt: stored_receipt} ->
              %{
                replayed: true,
                event: nil,
                seq: seq,
                event_id: stored_event["id"],
                client_msg_id: client_msg_id,
                dispositions:
                  Map.get(stored_receipt || %{}, "dispositions", get_in(stored_event, ["payload", "dispositions"]) || %{}),
                room_seq: Map.get(stored_receipt || %{}, "room_seq", seq),
                epoch_id: Map.get(stored_receipt || %{}, "epoch_id", room.epoch_id)
              }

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
                  updated_at: Support.now()
                ]
              )

              next_seq = room.room_seq + 1

              {dispositions, commands} =
                Enum.reduce(targets, {%{}, []}, fn target, {dispositions, commands} ->
                  mode = target_access_mode(target, readonly_targets)

                  {disposition, command} =
                    dispatch_target!(room, next_seq, target, mode, body, epoch_id, credential)

                  command = if command, do: [command | commands], else: commands
                  {Map.put(dispositions, target, disposition), command}
                end)

              payload =
                then(
                  %{
                    "body" => body,
                    "mentions" => mentions,
                    "dispositions" => dispositions,
                    "origin" => if(human?, do: "human", else: "automation")
                  },
                  fn p ->
                    p
                  end
                )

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
                if thread_id do
                  Threads.notify_followers!(room.id, thread_id, event["seq"], author_user_id)
                else
                  []
                end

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

              if human? do
                Support.store_mutation_receipt!(
                  room.id,
                  author_user_id,
                  "post_message",
                  client_msg_id,
                  req_digest,
                  stored
                )
              end

              %{
                replayed: false,
                event: event,
                seq: event["seq"],
                event_id: event["id"],
                client_msg_id: client_msg_id,
                dispositions: dispositions,
                commands: Enum.reverse(commands),
                room_id: room.id,
                room_seq: event["seq"],
                epoch_id: epoch_id,
                notified_user_ids: notified_followers
              }
          end
        end)

      case result do
        {:ok, %{event: event} = receipt} ->
          if event, do: EventLog.broadcast(event)
          Enum.each(Map.get(receipt, :commands, []), &Commands.broadcast(receipt.room_id, &1))
          {:ok, receipt}

        {:ok, receipt} ->
          {:ok, receipt}

        {:error, reason} ->
          {:error, reason}
      end
    end
  end

  @spec publish_reply(String.t(), String.t(), Credential.t(), map()) :: {:ok, map()} | {:error, term()}
  def publish_reply(workroom_id, run_id, credential, attrs) do
    with {:ok, body} <- validate_body(Support.attr(attrs, :body)),
         {:ok, turn_id} <- validate_turn_id(Support.attr(attrs, :turn_id)) do
      result =
        Repo.transaction(fn ->
          # Canonical lock ordering: task -> room -> run -> request -> lease -> approval (New P2).
          {_task, room} = Support.lock_task_and_room!(workroom_id)
          run = Support.lock_run!(run_id)
          request = Support.lock_request_of_run!(run)
          lease = Support.lock_run_lease!(run)

          Support.authorize_run_owner!(run, credential)
          Support.authorize_fence!(run, request, lease, attrs)

          if request.workroom_id != room.id do
            Repo.rollback(:workroom_mismatch)
          end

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
          silence_intent = Support.attr(attrs, :silence_intent) == true
          observed_session = valid_observed_native_session(Support.attr(attrs, :observed_native_session_id))

          cond do
            trimmed == "NO_REPLY" and mutation_evidence.clean_proven and not mutation_evidence.mutated ->
              Support.update_run!(run.id,
                active_turn_id: nil,
                active_turn_steer_mode: nil,
                last_turn_id: turn_id,
                observed_native_session_id: observed_session,
                state: "running"
              )

              approval_events = Approvals.expire_for_run!(room, run.id)
              final_seq = last_seq(approval_events, room.room_seq)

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

            trimmed == "NO_REPLY" or (silence_intent and request.access_mode == "writer" and mutation_evidence.mutated) ->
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

              Support.update_run!(run.id,
                active_turn_id: nil,
                active_turn_steer_mode: nil,
                last_turn_id: turn_id,
                observed_native_session_id: observed_session,
                state: "running"
              )

              approval_events = Approvals.expire_for_run!(%{room | room_seq: event["seq"]}, run.id)
              final_seq = last_seq(approval_events, event["seq"])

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
              thread_id = Threads.validate_thread!(room, Support.attr(attrs, :thread_id))
              mentions = Mentions.extract(body)

              event =
                append_agent_message!(room, run, request, turn_id, body, mentions, thread_id, attrs)

              # Keep observed_room_seq at S - 1 (the pre-publication causal watermark)
              # so invariant I3 (observed_room_seq == S - 1) holds on the durable row.
              Support.update_run!(run.id,
                active_turn_id: nil,
                active_turn_steer_mode: nil,
                last_turn_id: turn_id,
                observed_native_session_id: observed_session,
                state: "running"
              )

              {wakeups, notice, hops} = spend_hops!(room, run, request, event, mentions, attrs)
              seq_after_notice = (notice && notice["seq"]) || event["seq"]
              approval_events = Approvals.expire_for_run!(%{room | room_seq: seq_after_notice}, run.id)
              final_seq = last_seq(approval_events, seq_after_notice)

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
        end)

      with {:ok, receipt} <- result do
        # P2-03: Serialize chunk-mark teardown + terminal event broadcast through ChunkTracker
        # so no in-flight live chunk can fan out after terminal settlement!
        # Always broadcast `run:turn_ended` + authoritative `room:state_updated` on silent
        # `NO_REPLY` completions too (even with zero durable events/chunks) so browsers
        # immediately observe confirmed idle and drain queued steers!
        terminal_events =
          Enum.reject([receipt.event, receipt.notice] ++ Map.get(receipt, :approval_events, []), &is_nil/1)

        turn_outcome = if receipt.silent, do: "no_reply", else: "completed"

        ChunkTracker.settle_turn(
          receipt.room_id,
          {receipt.room_id, receipt.run_id, receipt.turn_id},
          terminal_events,
          turn_ended_outcome: turn_outcome
        )

        Query.broadcast_room_state(receipt.room_id)
        {:ok, Map.drop(receipt, [:room_id, :run_id, :turn_id, :approval_events])}
      end
    end
  end

  @spec hold_stale_reply(String.t(), String.t(), Credential.t(), map()) :: {:ok, map()} | {:error, term()}
  def hold_stale_reply(workroom_id, run_id, credential, attrs) do
    with {:ok, body} <- validate_body(Support.attr(attrs, :body)),
         {:ok, turn_id} <- validate_turn_id(Support.attr(attrs, :turn_id)) do
      result =
        Repo.transaction(fn ->
          # Canonical lock ordering: task -> room -> run -> request -> lease -> approval (New P2).
          {_task, room} = Support.lock_task_and_room!(workroom_id)
          run = Support.lock_run!(run_id)
          request = Support.lock_request_of_run!(run)
          lease = Support.lock_run_lease!(run)

          Support.authorize_run_owner!(run, credential)
          Support.authorize_fence!(run, request, lease, attrs)

          if request.workroom_id != room.id, do: Repo.rollback(:workroom_mismatch)
          if run.observed_room_seq >= room.room_seq, do: Repo.rollback(:reply_not_stale)

          existing = existing_held(run.id, turn_id)

          if existing do
            %{
              replayed: true,
              event: nil,
              seq: existing.event_seq,
              state: existing.state,
              reconcile_request_id: nil,
              approval_events: [],
              room_id: room.id,
              run_id: run.id,
              turn_id: turn_id
            }
          else
            # P1-04: First acceptance MUST be fenced to the live active turn so an arbitrary
            # turn_id can never append a stale draft or clear a real active turn.
            if run.active_turn_id != turn_id do
              Repo.rollback(:turn_not_active)
            end

            observed_session = valid_observed_native_session(Support.attr(attrs, :observed_native_session_id))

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
              "diff_summary" => Support.attr(attrs, :workspace_display)
            }

            {held_state, reconcile_request_id, attempt} =
              if attempt < @max_reconcile_attempts do
                attempt = attempt + 1

                request_id =
                  Support.insert_request!(%{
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
                root_request_id: Support.dump_uuid(root_id),
                reconcile_attempt: attempt,
                state: held_state,
                missed_events: missed_payload,
                workspace_display: Support.attr(attrs, :workspace_display)
              }
            ])

            Support.update_run!(run.id,
              observed_room_seq: run.observed_room_seq,
              active_turn_id: nil,
              active_turn_steer_mode: nil,
              last_turn_id: turn_id,
              observed_native_session_id: observed_session
            )

            # P1-08: Expire any pending approvals when the turn finalizes via held_draft.
            approval_events = Approvals.expire_for_run!(%{room | room_seq: event["seq"]}, run.id)

            %{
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
          end
        end)

      with {:ok, receipt} <- result do
        terminal_events =
          Enum.reject([receipt.event] ++ Map.get(receipt, :approval_events, []), &is_nil/1)

        ChunkTracker.settle_turn(receipt.room_id, {receipt.room_id, receipt.run_id, receipt.turn_id}, terminal_events)
        {:ok, Map.drop(receipt, [:room_id, :run_id, :turn_id, :approval_events])}
      end
    end
  end

  defp append_agent_message!(room, run, request, turn_id, body, mentions, thread_id, attrs) do
    payload =
      %{
        "body" => body,
        "mentions" => mentions,
        "mode" => request.access_mode,
        "turn_ref" => Support.attr(attrs, :turn_ref)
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
      readonly_targets = attrs |> Support.attr(:readonly_targets, []) |> List.wrap() |> MapSet.new()

      {wakeups, remaining, skipped} =
        Enum.reduce(targets, {[], room.agent_hops_remaining, []}, fn target, {wakeups, hops, skipped} ->
          if hops > 0 do
            request_id =
              Support.insert_request!(%{
                workroom_id: room.id,
                task_id: room.task_id,
                kind: "chat_turn",
                disposition: "wake",
                access_mode: target_access_mode(target, readonly_targets),
                target_agent_profile: target,
                cause_event_seq: event["seq"],
                epoch_id: room.epoch_id,
                reconcile_attempt: Support.attr(attrs, :reconcile_attempt, 0)
              })

            {[%{target: target, request_id: request_id} | wakeups], hops - 1, skipped}
          else
            {wakeups, hops, [target | skipped]}
          end
        end)

      Repo.update_all(
        from(w in "workrooms", where: w.id == type(^room.id, :binary_id)),
        set: [agent_hops_remaining: remaining, updated_at: Support.now()]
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
    case Support.active_writer_run(room, target) do
      %{id: run_id, active_turn_id: active_turn_id, active_turn_steer_mode: "native_mid_turn"}
      when access_mode == "writer" ->
        Support.insert_request!(%{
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
          Support.insert_command!(run_id, "steer",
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
        Support.insert_request!(%{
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
    before_head = Support.attr(attrs, :before_head)
    after_head = Support.attr(attrs, :after_head)
    before_status = Support.attr(attrs, :before_status_sha256)
    after_status = Support.attr(attrs, :after_status_sha256)
    before_content = Support.attr(attrs, :before_content_sha256)
    after_content = Support.attr(attrs, :after_content_sha256)
    raw_tools = Support.attr(attrs, :mutating_tools)
    tools_observed = is_list(raw_tools) and Enum.all?(raw_tools, &is_binary/1)
    mutating_tools = if tools_observed, do: raw_tools, else: []
    evidence_source = Support.attr(attrs, :mutation_evidence_status)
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
      is_integer(Support.attr(attrs, :mutated_files)) and Support.attr(attrs, :mutated_files) > 0 ->
        Support.attr(attrs, :mutated_files)

      is_list(Support.attr(attrs, :mutated_paths)) ->
        length(Support.attr(attrs, :mutated_paths))

      is_map(Support.attr(attrs, :workspace_display)) ->
        changed =
          get_in(Support.attr(attrs, :workspace_display), ["changed_paths"]) ||
            get_in(Support.attr(attrs, :workspace_display), [:changed_paths]) || 0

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

  defp existing_message(_room_id, nil, _client_msg_id, _req_digest), do: nil

  defp existing_message(room_id, user_id, client_msg_id, req_digest) do
    case Support.lookup_mutation_receipt(room_id, user_id, "post_message", client_msg_id, req_digest) do
      :conflict ->
        :conflict

      {:replay, stored} ->
        event =
          Repo.one(
            from(e in "room_events",
              where:
                e.workroom_id == type(^room_id, :binary_id) and e.author_user_id == type(^user_id, :binary_id) and
                  e.client_msg_id == ^client_msg_id,
              select: %{id: e.id, seq: e.seq, payload: e.payload}
            )
          )

        %{
          seq: stored["seq"] || (event && event.seq),
          event: %{
            "id" => stored["event_id"] || (event && Support.uuid_string(event.id)),
            "payload" => (event && event.payload) || %{}
          },
          receipt: stored
        }

      :none ->
        from(e in "room_events",
          where:
            e.workroom_id == type(^room_id, :binary_id) and e.author_user_id == type(^user_id, :binary_id) and
              e.client_msg_id == ^client_msg_id,
          select: %{id: e.id, seq: e.seq, payload: e.payload}
        )
        |> Repo.one()
        |> case do
          nil ->
            nil

          row ->
            %{
              seq: row.seq,
              event: %{"id" => Support.uuid_string(row.id), "payload" => row.payload},
              receipt: nil
            }
        end
    end
  end

  defp existing_held(run_id, turn_id) do
    Repo.one(
      from(h in "held_drafts",
        where: h.run_id == type(^Support.uuid!(run_id), :binary_id) and h.turn_id == ^turn_id,
        select: %{event_seq: h.event_seq, state: h.state}
      )
    )
  end

  defp reconcile_attempts(root_request_id) do
    from(e in "execution_requests",
      where:
        e.root_request_id == type(^Support.uuid!(root_request_id), :binary_id) and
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
