defmodule SymmetryControl.Gdd.Grants do
  @moduledoc """
  Server-persisted human confirmation grants bound to exact
  `(task_id, action_key, provider, destination_repo, target_branch)` plus
  Mode 2 stage request discovery and write-once run subject freezing.
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Archive.Bounds
  alias SymmetryControl.Clock
  alias SymmetryControl.Execution.Fence
  alias SymmetryControl.Execution.Fence.Lease
  alias SymmetryControl.Gdd.Advance
  alias SymmetryControl.Params
  alias SymmetryControl.Repo
  alias SymmetryControl.Runs.Run
  alias SymmetryControl.UUID
  alias SymmetryControl.Workrooms.Command
  alias SymmetryControl.Workrooms.RoomAccess

  @oid_regex ~r/^([0-9a-f]{40}|[0-9a-f]{64})$/

  @active_agent_run_states Run.active_states()
  @agent_run_kinds ["gdd_stage", "gate_check", "external_effect"]

  @doc """
  Records an authenticated, server-persisted human confirmation grant bound to exact
  `(task_id, action_key, provider, destination_repo, target_branch)`.
  """
  @spec grant_human_confirmation(String.t(), Credential.t(), map()) ::
          {:ok, map()} | {:error, term()}
  def grant_human_confirmation(task_id, %Credential{kind: :user_session} = cred, attrs) do
    action_key = Params.get(attrs, :action_key)
    provider = Params.get(attrs, :provider)
    destination_repo = Params.get(attrs, :destination_repo)
    target_branch = Params.get(attrs, :target_branch)
    actor = grant_actor(cred)

    with {:ok, task_uuid} <- Ecto.UUID.cast(task_id),
         true <- is_binary(action_key) and byte_size(action_key) in 8..255,
         true <- provider in ["github", "azure_devops"],
         true <-
           is_binary(destination_repo) and String.trim(destination_repo) != "" and byte_size(destination_repo) <= 255,
         true <- Advance.valid_branch?(target_branch) do
      Repo.transaction(fn ->
        {task, room} = Command.lock_task_and_room_by_task!(task_uuid)
        RoomAccess.authorize_room_member!(room, cred)
        if task.driver_user_id != cred.user_id, do: Repo.rollback(:driver_mismatch)

        grant_id = Ecto.UUID.generate()

        row = %{
          id: Ecto.UUID.dump!(grant_id),
          task_id: Ecto.UUID.dump!(task_uuid),
          action_key: action_key,
          provider: provider,
          destination_repo: String.trim(destination_repo),
          target_branch: target_branch,
          granted_by_user_id: Ecto.UUID.dump!(cred.user_id),
          granted_by_actor: actor,
          inserted_at: Clock.now()
        }

        case Repo.insert_all("gdd_human_confirmation_grants", [row],
               on_conflict: :nothing,
               returning: [:id, :task_id, :action_key, :provider, :destination_repo, :target_branch, :granted_by_actor]
             ) do
          {1, [inserted]} ->
            normalize_grant(inserted)

          {0, _} ->
            existing =
              Repo.one!(
                from(g in "gdd_human_confirmation_grants",
                  where: g.task_id == type(^task_uuid, :binary_id) and g.action_key == ^action_key,
                  select: %{
                    id: g.id,
                    task_id: g.task_id,
                    action_key: g.action_key,
                    provider: g.provider,
                    destination_repo: g.destination_repo,
                    target_branch: g.target_branch,
                    granted_by_actor: g.granted_by_actor
                  }
                )
              )

            norm = normalize_grant(existing)

            if norm["provider"] == provider and norm["destination_repo"] == String.trim(destination_repo) and
                 norm["target_branch"] == target_branch do
              norm
            else
              Repo.rollback(:idempotency_conflict)
            end
        end
      end)
    else
      _other -> {:error, :invalid_grant}
    end
  end

  def grant_human_confirmation(_task_id, _cred, _attrs), do: {:error, :unauthorized_credential_class}

  # `email` is nullable; the result fits `granted_by_actor varchar(255)`.
  defp grant_actor(%Credential{user: user, user_id: user_id}) do
    named = user && Enum.find([user.email, user.display_name], &(is_binary(&1) and String.trim(&1) != ""))
    Bounds.trim_utf8(named || user_id, 255)
  end

  @doc "Attaches any persisted human confirmation grant matching `(task_id, action_key)`."
  @spec attach_human_grant(map()) :: map()
  def attach_human_grant(intent) do
    grant =
      Repo.one(
        from(g in "gdd_human_confirmation_grants",
          where: g.task_id == type(^intent.task_id, :binary_id) and g.action_key == ^intent.action_key,
          select: %{
            id: g.id,
            task_id: g.task_id,
            action_key: g.action_key,
            provider: g.provider,
            destination_repo: g.destination_repo,
            target_branch: g.target_branch,
            granted_by_actor: g.granted_by_actor
          }
        )
      )

    custody =
      case intent.admitted_instance_id do
        inst_id when is_binary(inst_id) ->
          Repo.one(
            from(i in "instances",
              where:
                i.id == type(^inst_id, :binary_id) and i.instance_kind == "automation" and
                  i.status == "active" and is_nil(i.revoked_at) and
                  i.isolated_vcs_custody_verified == true and
                  not is_nil(i.isolated_vcs_provider) and not is_nil(i.isolated_vcs_principal),
              select: %{
                provider: i.isolated_vcs_provider,
                principal: i.isolated_vcs_principal,
                credential_fingerprint: i.isolated_vcs_credential_fingerprint
              }
            )
          )

        _other ->
          nil
      end

    intent
    |> Map.put(:human_grant, if(grant, do: normalize_grant(grant)))
    |> Map.put(:isolated_vcs_custody_verified, not is_nil(custody))
    |> Map.put(:isolated_vcs_provider, custody && custody.provider)
    |> Map.put(:isolated_vcs_principal, custody && custody.principal)
    |> Map.put(:isolated_vcs_credential_fingerprint, custody && custody.credential_fingerprint)
  end

  @doc """
  Lists pending Mode 2 GDD stage execution_requests belonging to this instance's team
  so the daemon's production loop can claim and drive stages end-to-end.

  Writer stages are listed only for Tasks bound to this instance's worktree (D2/D7);
  an unbound writer stage is not offered as runnable, so the daemon never admits or
  executes one in its own working directory. Read-only stages keep their behavior.
  """
  @spec list_stage_requests_for_instance(String.t(), keyword()) :: [map()]
  def list_stage_requests_for_instance(instance_id, opts \\ []) do
    limit = Keyword.get(opts, :limit, 20)

    from(e in "execution_requests",
      join: t in "tasks",
      on: t.id == e.task_id,
      join: p in "projects",
      on: p.id == t.project_id,
      join: u in "users",
      on: u.team_id == p.team_id,
      join: i in "instances",
      on: i.owner_user_id == u.id and i.id == type(^instance_id, :binary_id),
      left_join: wt in "worktrees",
      on: wt.id == t.worktree_id,
      where:
        e.disposition == "stage" and e.state == "pending" and
          t.execution_mode == "gdd" and
          (e.access_mode != "writer" or (not is_nil(t.worktree_id) and not is_nil(t.host_instance_id))) and
          (is_nil(t.host_instance_id) or t.host_instance_id == i.id),
      order_by: [asc: e.cause_event_seq, asc: e.inserted_at, asc: e.id],
      limit: ^limit,
      select: %{
        id: e.id,
        workroom_id: e.workroom_id,
        task_id: e.task_id,
        kind: e.kind,
        stage: e.stage,
        access_mode: e.access_mode,
        mode_generation: t.mode_generation,
        contract_rev: t.current_contract_rev,
        check_policy_sha256: t.check_policy_sha256,
        bundle_revision_id: t.active_bundle_revision_id,
        local_worktree_id: wt.local_worktree_id,
        seed_payload: e.seed_payload
      }
    )
    |> Repo.all()
    |> Enum.map(fn row ->
      %{
        "execution_request_id" => UUID.string(row.id),
        "workroom_id" => UUID.string(row.workroom_id),
        "task_id" => UUID.string(row.task_id),
        "kind" => row.kind,
        "stage" => row.stage,
        "access_mode" => row.access_mode,
        "mode_generation" => row.mode_generation,
        "contract_rev" => row.contract_rev,
        "check_policy_sha256" =>
          if(is_binary(row.check_policy_sha256), do: Base.encode16(row.check_policy_sha256, case: :lower)),
        "bundle_revision_id" => UUID.string(row.bundle_revision_id),
        "local_worktree_id" => row.local_worktree_id,
        "seed_payload" => row.seed_payload || %{}
      }
    end)
  end

  @doc """
  Binds the frozen checkpoint `subject_commit_oid` onto an active writer `implement`/`simplify`
  stage run owned by `instance_id` (write-once; conflicting OID fails closed).
  """
  @spec freeze_run_subject(String.t(), String.t(), String.t(), map(), keyword()) :: {:ok, map()} | {:error, term()}
  def freeze_run_subject(run_id, instance_id, subject_commit_oid, fence_attrs, opts \\ []) when is_map(fence_attrs) do
    with {:ok, run_uuid} <- Ecto.UUID.cast(run_id),
         {:ok, _instance_uuid} <- Ecto.UUID.cast(instance_id),
         true <- is_binary(subject_commit_oid) and Regex.match?(@oid_regex, subject_commit_oid) do
      Repo.transaction(fn ->
        fence = Fence.lock_instance!(run_uuid, instance_id, fence_attrs, opts)
        run = fence.run
        request = fence.request
        now = Clock.now()

        cond do
          run.state not in ["claimed", "running"] or request.disposition != "stage" or
            request.stage not in ["implement", "simplify"] or
              not Lease.lease_live?(fence.lease.expires_at, now) ->
            Repo.rollback(:ownership_lost)

          is_binary(run.subject_commit_oid) and run.subject_commit_oid != subject_commit_oid ->
            Repo.rollback(:subject_frozen)

          true ->
            Repo.update_all(
              from(r in "runs", where: r.id == type(^run_uuid, :binary_id)),
              set: [subject_commit_oid: subject_commit_oid, updated_at: now]
            )

            %{"run_id" => run_uuid, "subject_commit_oid" => subject_commit_oid}
        end
      end)
    else
      _other -> {:error, :invalid_subject}
    end
  end

  defp normalize_grant(row) do
    %{
      "grant_id" => UUID.string(row.id),
      "task_id" => UUID.string(row.task_id),
      "action_key" => row.action_key,
      "provider" => row.provider,
      "destination_repo" => row.destination_repo,
      "target_branch" => row.target_branch,
      "granted_by" => row.granted_by_actor
    }
  end

  @doc false
  def envelope_matches_intent?(%{} = envelope, intent) do
    Map.get(envelope, "task_id") == intent.task_id and
      Map.get(envelope, "action_key") == intent.action_key and
      Map.get(envelope, "stage") == intent.stage and
      Map.get(envelope, "subject_commit_oid") == intent.subject_commit_oid
  end

  @doc false
  def normalize_destination(nil), do: nil

  def normalize_destination(dest) when is_map(dest) do
    allowed = ~w(provider repository organization project repository_id source_branch target_branch expected_author)
    cleaned = for {k, v} <- dest, key = to_string(k), key in allowed, not is_nil(v), into: %{}, do: {key, v}
    if map_size(cleaned) == 0, do: nil, else: cleaned
  end

  def normalize_destination(_other), do: nil

  @doc false
  def valid_publish_destination?(%{"provider" => provider} = dest) when provider in ["github", "azure_devops"] do
    provider_ok? =
      case provider do
        "github" ->
          repo = Map.get(dest, "repository")
          is_binary(repo) and match?([owner, name] when owner != "" and name != "", String.split(repo, "/", parts: 2))

        "azure_devops" ->
          Enum.all?(~w(organization project repository_id), &nonblank?(Map.get(dest, &1)))
      end

    Advance.valid_branch?(Map.get(dest, "source_branch")) and
      Advance.valid_branch?(Map.get(dest, "target_branch")) and
      nonblank?(Map.get(dest, "expected_author")) and provider_ok?
  end

  def valid_publish_destination?(_other), do: false

  defp nonblank?(value), do: is_binary(value) and String.trim(value) != ""

  @doc """
  Authorizes a GDD intent producer for `task`: the instance must belong to the task's
  project team and either host the task or own an active agent run on it.
  """
  @spec authorize_task_instance!(map(), Credential.t()) :: :ok
  def authorize_task_instance!(task, %Credential{kind: :instance_token, instance_id: instance_id})
      when is_binary(instance_id) do
    cond do
      not instance_member_of_task_team?(task, instance_id) -> Repo.rollback(:unauthorized)
      task.host_instance_id == instance_id -> :ok
      owns_active_agent_run?(task.id, instance_id) -> :ok
      true -> Repo.rollback(:unauthorized)
    end
  end

  def authorize_task_instance!(_task, _credential), do: Repo.rollback(:unauthorized_credential_class)

  defp instance_member_of_task_team?(task, instance_id) do
    Repo.exists?(
      from(p in "projects",
        join: u in "users",
        on: u.team_id == p.team_id,
        join: i in "instances",
        on: i.owner_user_id == u.id,
        where: p.id == type(^task.project_id, :binary_id) and i.id == type(^instance_id, :binary_id)
      )
    )
  end

  defp owns_active_agent_run?(task_id, instance_id) do
    Repo.exists?(
      from(r in "runs",
        join: e in "execution_requests",
        on: e.id == r.execution_request_id,
        where:
          e.task_id == type(^task_id, :binary_id) and r.instance_id == type(^instance_id, :binary_id) and
            e.kind in ^@agent_run_kinds and r.state in ^@active_agent_run_states
      )
    )
  end
end
