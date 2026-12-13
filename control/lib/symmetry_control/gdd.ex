defmodule SymmetryControl.Gdd do
  @moduledoc """
  GDD autonomous pipeline control surface.

  `Pause & Take Over` increments `tasks.mode_generation`, marks pausing if a writer
  run is still stopping, and fences every intent and review request of the superseded
  generation. `Resume GDD` refuses while any admitted/unknown effect is unreconciled
  or a pausing writer run lacks stop-proof, then atomically transitions the task back
  to `gdd` and enqueues the durable first stage execution request.
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.CanonicalJson
  alias SymmetryControl.Gdd.Advance
  alias SymmetryControl.Gdd.Grants
  alias SymmetryControl.Gdd.Intents
  alias SymmetryControl.Repo
  alias SymmetryControl.Workrooms.EventLog
  alias SymmetryControl.Workrooms.Support

  @dependent_stages ~w(review gates publish)
  @branch_regex ~r/^[A-Za-z0-9][A-Za-z0-9._\/-]{0,254}$/
  @unsafe_branch_regex ~r/\.\.|@\{|\/\//

  defdelegate create_intent(attrs, credential), to: Intents, as: :create
  defdelegate admit_intent(intent_id, instance_id, run_id \\ nil, opts \\ []), to: Intents, as: :admit
  defdelegate intents(task_id), to: Intents, as: :for_task
  defdelegate list_intents_for_instance(instance_id, opts \\ []), to: Intents, as: :list_for_instance
  defdelegate unresolved?(task_id), to: Intents
  defdelegate action_key(attrs), to: Intents
  defdelegate reconcile_intent(intent_id, instance_id, state, receipt, opts \\ []), to: Intents, as: :reconcile
  defdelegate grant_human_confirmation(task_id, credential, attrs), to: Grants
  defdelegate default_check_policy_sha256(), to: Intents
  defdelegate list_stage_requests_for_instance(instance_id, opts \\ []), to: Grants
  defdelegate freeze_run_subject(run_id, instance_id, subject_commit_oid), to: Grants

  @doc "Next GDD stage after a positively settled stage, or nil after `publish`."
  defdelegate next_stage(stage), to: Advance

  @doc """
  Fences every external effect of a generation superseded by takeover.

  Runs inside the caller's transaction while `tasks` is row-locked.
  """
  @spec fence_generation!(String.t(), integer()) :: [map()]
  def fence_generation!(task_id, fenced_generation) do
    intents = Intents.invalidate_for_takeover!(task_id, fenced_generation)
    reviews = SymmetryControl.PrReview.fence_for_takeover!(task_id, fenced_generation)
    intents ++ reviews
  end

  @doc """
  Resumes autonomous GDD execution for the driver on a fresh `mode_generation`,
  enqueuing the first durable stage execution request transactionally.
  """
  @spec resume_gdd(String.t(), Credential.t(), map()) ::
          {:ok, map()} | {:error, term()}
  def resume_gdd(task_id, %Credential{kind: :user_session} = credential, attrs) do
    expected_driver = Support.attr(attrs, :expected_driver_revision)
    expected_mode = Support.attr(attrs, :expected_mode_generation)
    base_branch = normalize_base_branch(attrs)
    consented_paths = normalize_consented_paths(attrs)
    client_command_id = Support.attr(attrs, :client_command_id)

    cond do
      not is_integer(expected_driver) or expected_driver < 1 or
        not is_integer(expected_mode) or expected_mode < 0 ->
        {:error, :invalid_revision}

      not valid_branch?(base_branch) ->
        {:error, :invalid_branch}

      consented_paths == :invalid ->
        {:error, :invalid_consented_paths}

      true ->
        digest =
          CanonicalJson.sha256(%{
            "task_id" => task_id,
            "action" => "resume_gdd",
            "expected_driver_revision" => expected_driver,
            "expected_mode_generation" => expected_mode,
            "base_branch" => base_branch,
            "consented_paths" => consented_paths
          })

        fn ->
          {task, room} = Support.lock_task_and_room_by_task!(task_id)
          Support.authorize_room_member!(room, credential)

          case Support.lookup_mutation_receipt(
                 room.id,
                 credential.user_id,
                 "resume_gdd",
                 client_command_id,
                 digest
               ) do
            :conflict ->
              Repo.rollback(:idempotency_conflict)

            {:replay, stored} ->
              replay_resume(room, stored)

            :none ->
              resume_tx(
                task,
                room,
                credential,
                expected_driver,
                expected_mode,
                base_branch,
                consented_paths,
                client_command_id,
                digest
              )
          end
        end
        |> Repo.transaction()
        |> tap_broadcast()
    end
  end

  def resume_gdd(_task_id, _credential, _attrs), do: {:error, :unauthorized_credential_class}

  @doc "Advances a GDD task to the next pipeline stage inside the caller's transaction."
  defdelegate advance_stage_tx!(task, intent, accepted_state), to: Advance

  @doc false
  def valid_branch?(branch) when is_binary(branch) do
    byte_size(branch) in 1..255 and
      Regex.match?(@branch_regex, branch) and
      not Regex.match?(@unsafe_branch_regex, branch) and
      not String.ends_with?(branch, "/") and
      not String.ends_with?(branch, ".") and
      not String.ends_with?(branch, ".lock")
  end

  def valid_branch?(_branch), do: false

  defp normalize_base_branch(attrs) do
    case Support.attr(attrs, :base_branch) do
      nil -> "main"
      value -> value
    end
  end

  defp normalize_consented_paths(attrs) do
    case Support.attr(attrs, :consented_paths) do
      nil ->
        []

      paths when is_list(paths) and length(paths) <= 200 ->
        if Enum.all?(paths, &(is_binary(&1) and byte_size(String.trim(&1)) in 1..512)),
          do: Enum.map(paths, &String.trim/1),
          else: :invalid

      _other ->
        :invalid
    end
  end

  defp resume_tx(
         task,
         room,
         credential,
         expected_driver,
         expected_mode,
         base_branch,
         consented_paths,
         client_command_id,
         digest
       ) do
    cond do
      task.driver_user_id != credential.user_id ->
        Repo.rollback(:driver_mismatch)

      task.driver_revision != expected_driver ->
        Repo.rollback(:driver_revision_mismatch)

      task.mode_generation != expected_mode ->
        Repo.rollback(:mode_generation_mismatch)

      task.execution_mode != "interactive" ->
        Repo.rollback(:execution_mode_mismatch)

      pausing_stop_unproven?(task, room) ->
        Repo.rollback(:unproven_stop)

      Intents.unresolved?(task.id) ->
        Repo.rollback(:unresolved_intents)

      true ->
        next_generation = task.mode_generation + 1
        next_revision = task.driver_revision + 1
        {frozen_contract_rev, frozen_policy_sha256, frozen_bundle_id} = freeze_task_tuple!(task, room)
        repo_meta = Advance.project_repository_metadata(room.project_id)

        Repo.update_all(
          from(t in "tasks", where: t.id == type(^task.id, :binary_id)),
          set: [
            execution_mode: "gdd",
            mode_generation: next_generation,
            driver_revision: next_revision,
            current_contract_rev: frozen_contract_rev,
            check_policy_sha256: frozen_policy_sha256,
            gdd_base_branch: base_branch,
            active_bundle_revision_id: Support.dump_uuid(frozen_bundle_id),
            pausing_until_stop_of_run_id: nil,
            updated_at: Support.now()
          ]
        )

        event =
          EventLog.append!(room, %{
            kind: "driver_changed",
            author_kind: "user",
            author_user_id: credential.user_id,
            payload: %{
              "previous_driver_user_id" => task.driver_user_id,
              "driver_user_id" => credential.user_id,
              "driver_revision" => next_revision,
              "mode_generation" => next_generation,
              "execution_mode" => "gdd",
              "base_branch" => base_branch,
              "reason" => "resume_gdd"
            }
          })

        first_stage = hd(Advance.stage_order())

        first_request_id =
          Advance.enqueue_stage_request!(
            %{
              task
              | mode_generation: next_generation,
                current_contract_rev: frozen_contract_rev,
                check_policy_sha256: frozen_policy_sha256,
                gdd_base_branch: base_branch,
                active_bundle_revision_id: frozen_bundle_id
            },
            room,
            first_stage,
            event["seq"],
            %{
              "mode_generation" => next_generation,
              "stage" => first_stage,
              "base_branch" => base_branch,
              "contract_rev" => frozen_contract_rev,
              "check_policy_sha256" => Base.encode16(frozen_policy_sha256, case: :lower),
              "bundle_revision_id" => frozen_bundle_id
            }
            |> Advance.maybe_put_consented_paths(consented_paths)
            |> Map.merge(repo_meta)
          )

        Support.store_mutation_receipt!(
          room.id,
          credential.user_id,
          "resume_gdd",
          client_command_id,
          digest,
          %{
            "driver_revision" => next_revision,
            "mode_generation" => next_generation,
            "execution_request_id" => first_request_id,
            "first_stage" => first_stage,
            "base_branch" => base_branch,
            "event" => event,
            "event_seq" => event["seq"]
          }
        )

        %{
          event: event,
          event_seq: event["seq"],
          driver_revision: next_revision,
          mode_generation: next_generation,
          execution_request_id: first_request_id,
          first_stage: first_stage,
          base_branch: base_branch,
          contract_rev: frozen_contract_rev,
          check_policy_sha256: Base.encode16(frozen_policy_sha256, case: :lower),
          bundle_revision_id: frozen_bundle_id,
          required_stages: @dependent_stages,
          replayed: false,
          room_id: room.id
        }
    end
  end

  defp freeze_task_tuple!(task, room) do
    contract_rev = task.current_contract_rev || 1

    policy_sha256 =
      if is_binary(task.check_policy_sha256) and byte_size(task.check_policy_sha256) == 32 do
        task.check_policy_sha256
      else
        Intents.default_check_policy_sha256()
      end

    bundle_id =
      task.active_bundle_revision_id ||
        latest_team_bundle_revision_id(room.project_id)

    if is_nil(bundle_id) do
      Repo.rollback(:missing_bundle)
    end

    {contract_rev, policy_sha256, bundle_id}
  end

  defp latest_team_bundle_revision_id(project_id) do
    case Repo.one(
           from(b in "harness_bundle_revisions",
             join: p in "projects",
             on: p.team_id == b.team_id,
             where: p.id == type(^project_id, :binary_id),
             order_by: [desc: b.revision, desc: b.inserted_at],
             limit: 1,
             select: b.id
           )
         ) do
      nil -> nil
      id -> Support.uuid_string(id)
    end
  end

  defp pausing_stop_unproven?(task, room) do
    # P1-01: Pausing barrier clears ONLY via durable physical worktree release / stop-proof
    # (which nulls `tasks.pausing_until_stop_of_run_id`), NEVER from `Runs.settle` alone!
    pausing_barrier_open? = is_binary(task.pausing_until_stop_of_run_id)

    claimed_writer? =
      is_binary(task.worktree_id) and
        Repo.exists?(
          from(c in "worktree_claims",
            where:
              c.worktree_id == type(^task.worktree_id, :binary_id) and
                (not is_nil(c.owner_run_id) or not is_nil(c.fenced_until_stop_of_run_id))
          )
        )

    active_writer? =
      Repo.exists?(
        from(r in "runs",
          join: e in "execution_requests",
          on: e.id == r.execution_request_id,
          where:
            e.workroom_id == type(^room.id, :binary_id) and r.access_mode == "writer" and
              r.state in ["claimed", "running", "stopping"]
        )
      )

    pausing_barrier_open? or claimed_writer? or active_writer?
  end

  defp tap_broadcast({:ok, %{replayed: false, event: event} = receipt}) when is_map(event) do
    EventLog.broadcast(event)
    {:ok, Map.delete(receipt, :room_id)}
  end

  defp tap_broadcast({:ok, receipt}), do: {:ok, Map.delete(receipt, :room_id)}
  defp tap_broadcast(error), do: error

  defp replay_resume(room, stored) do
    %{
      event: stored["event"],
      event_seq: stored["event_seq"],
      driver_revision: stored["driver_revision"],
      mode_generation: stored["mode_generation"],
      execution_request_id: stored["execution_request_id"],
      first_stage: stored["first_stage"] || "implement",
      base_branch: stored["base_branch"] || "main",
      required_stages: @dependent_stages,
      replayed: true,
      room_id: room.id
    }
  end
end
