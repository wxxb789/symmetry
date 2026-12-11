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
  alias SymmetryControl.Gdd.Grants
  alias SymmetryControl.Gdd.Intents
  alias SymmetryControl.Repo
  alias SymmetryControl.Workrooms.EventLog
  alias SymmetryControl.Workrooms.Support

  @dependent_stages ~w(review gates publish)
  @stage_order ~w(implement simplify review gates publish)
  @branch_regex ~r/^[A-Za-z0-9][A-Za-z0-9._\/-]{0,254}$/
  @unsafe_branch_regex ~r/\.\.|@\{|\/\//

  defdelegate create_intent(attrs, credential), to: Intents, as: :create
  defdelegate admit_intent(intent_id, instance_id, run_id \\ nil, opts \\ []), to: Intents, as: :admit
  defdelegate settle_intent(intent_id, instance_id, state, remote_receipt), to: Intents, as: :settle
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
  @spec next_stage(String.t()) :: String.t() | nil
  def next_stage("implement"), do: "simplify"
  def next_stage("simplify"), do: "review"
  def next_stage("review"), do: "gates"
  def next_stage("gates"), do: "publish"
  def next_stage(_stage), do: nil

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

  @doc """
  Advances a GDD task to the next pipeline stage inside the caller's transaction
  after an exact-tuple positive receipt is accepted.

  Returns the enqueued `execution_request_id` or `nil` when `stage == "publish"`.
  """
  @spec advance_stage_tx!(map(), map(), String.t()) :: String.t() | nil
  def advance_stage_tx!(task, intent, accepted_state) do
    next = next_stage(intent.stage)

    if task.execution_mode == "gdd" and task.mode_generation == intent.mode_generation and
         accepted_state in ["succeeded", "already_issued"] and is_binary(next) do
      case Repo.one(from(w in "workrooms", where: w.task_id == type(^task.id, :binary_id), select: w.id)) do
        nil ->
          nil

        room_bin ->
          room = Support.lock_room!(Support.uuid_string(room_bin))
          base_branch = Map.get(task, :gdd_base_branch) || "main"
          repo_meta = project_repository_metadata(task.project_id)
          consented_paths = latest_stage_consented_paths(task.id, task.mode_generation)

          event =
            EventLog.append!(room, %{
              kind: "system_notice",
              author_kind: "system",
              payload: %{
                "notice" => "gdd_stage_enqueued",
                "stage" => next,
                "previous_stage" => intent.stage,
                "mode_generation" => task.mode_generation,
                "subject_commit_oid" => intent.subject_commit_oid,
                "base_branch" => base_branch
              }
            })

          seed =
            %{
              "mode_generation" => task.mode_generation,
              "stage" => next,
              "base_branch" => base_branch,
              if(next in ["implement", "simplify"], do: "input_subject_commit_oid", else: "subject_commit_oid") =>
                intent.subject_commit_oid,
              "contract_rev" => intent.contract_rev,
              "check_policy_sha256" => Base.encode16(intent.check_policy_sha256, case: :lower),
              "bundle_revision_id" => intent.bundle_revision_id
            }
            |> maybe_put_consented_paths(consented_paths)
            |> Map.merge(repo_meta)

          enqueue_stage_request!(task, room, next, event["seq"], seed)
      end
    end
  end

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

  defp maybe_put_consented_paths(map, paths) when is_list(paths) and paths != [] do
    Map.put(map, "consented_paths", paths)
  end

  defp maybe_put_consented_paths(map, _paths), do: map

  defp latest_stage_consented_paths(task_id, mode_generation) do
    case Repo.one(
           from(e in "execution_requests",
             where:
               e.task_id == type(^task_id, :binary_id) and e.disposition == "stage" and
                 fragment("?->>'mode_generation' = ?", e.seed_payload, ^Integer.to_string(mode_generation)) and
                 fragment("? \\? 'consented_paths'", e.seed_payload),
             order_by: [desc: e.inserted_at, desc: e.id],
             limit: 1,
             select: e.seed_payload
           )
         ) do
      %{"mode_generation" => ^mode_generation, "consented_paths" => paths} when is_list(paths) -> paths
      _other -> []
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
        repo_meta = project_repository_metadata(room.project_id)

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

        first_stage = hd(@stage_order)

        first_request_id =
          enqueue_stage_request!(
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
            |> maybe_put_consented_paths(consented_paths)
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

  defp project_repository_metadata(nil), do: %{}

  defp project_repository_metadata(project_id) do
    case Repo.one(
           from(r in "repositories",
             where: r.project_id == type(^project_id, :binary_id),
             order_by: [asc: r.id],
             limit: 1,
             select: %{id: r.id, provider: r.provider, full_name: r.full_name, external_id: r.external_id}
           )
         ) do
      nil ->
        %{}

      repo ->
        base = %{
          "provider" => repo.provider,
          "repository" => repo.full_name,
          "repository_id" => repo.external_id
        }

        # P1-01: Propagate Azure DevOps `organization` and `project` from trigger metadata
        # or canonical `org/project/repo` full_name across ALL successor stage requests!
        if repo.provider == "azure_devops" do
          {org, proj} = resolve_azure_repo_coords(repo)

          base
          |> then(&if(is_binary(org) and org != "", do: Map.put(&1, "organization", org), else: &1))
          |> then(&if(is_binary(proj) and proj != "", do: Map.put(&1, "project", proj), else: &1))
        else
          base
        end
    end
  end

  defp resolve_azure_repo_coords(repo) do
    trigger_coords =
      Repo.one(
        from(t in "automation_triggers",
          where: t.repository_id == ^repo.id and t.provider == "azure_devops",
          order_by: [desc: t.updated_at, desc: t.id],
          limit: 1,
          select: %{organization: t.organization, project_name: t.project_name}
        )
      )

    {fallback_org, fallback_proj} =
      case String.split(to_string(repo.full_name || ""), "/", trim: true) do
        [org, proj, _repo_name | _] -> {org, proj}
        _other -> {nil, nil}
      end

    {
      (trigger_coords && trigger_coords.organization) || fallback_org,
      (trigger_coords && trigger_coords.project_name) || fallback_proj
    }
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

  defp enqueue_stage_request!(task, room, stage, cause_event_seq, seed_payload) do
    {kind, access_mode} = stage_request_spec(stage)

    Support.insert_request!(%{
      workroom_id: room.id,
      task_id: task.id,
      kind: kind,
      stage: stage,
      disposition: "stage",
      access_mode: access_mode,
      target_agent_profile: room.default_agent_profile || "gdd",
      cause_event_seq: cause_event_seq,
      epoch_id: room.epoch_id,
      seed_payload: seed_payload,
      state: "pending"
    })
  end

  defp stage_request_spec("gates"), do: {"gate_check", "readonly"}
  defp stage_request_spec("publish"), do: {"external_effect", "readonly"}
  defp stage_request_spec("review"), do: {"gdd_stage", "readonly"}
  defp stage_request_spec(_writer_stage), do: {"gdd_stage", "writer"}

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
