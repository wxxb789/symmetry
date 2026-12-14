defmodule SymmetryControl.Gdd.Advance do
  @moduledoc """
  Stage advancement for an accepted GDD receipt.

  Owns the successor stage table, its room notice, and the durable execution
  request enqueued for the next stage. It never calls back into `Gdd` or
  `Intents`, so receipt settlement has one direction: `Intents -> Advance`.
  """

  import Ecto.Query

  alias SymmetryControl.Repo
  alias SymmetryControl.UUID
  alias SymmetryControl.Workrooms.Admission
  alias SymmetryControl.Workrooms.Command
  alias SymmetryControl.Workrooms.EventLog

  @stage_order ~w(implement simplify review gates publish)
  @branch_regex ~r/^[A-Za-z0-9][A-Za-z0-9._\/-]{0,254}$/
  @unsafe_branch_regex ~r/\.\.|@\{|\/\//

  @doc "True when `branch` is a safe Git ref name segment."
  @spec valid_branch?(term()) :: boolean()
  def valid_branch?(branch) when is_binary(branch) do
    byte_size(branch) in 1..255 and
      Regex.match?(@branch_regex, branch) and
      not Regex.match?(@unsafe_branch_regex, branch) and
      not String.ends_with?(branch, "/") and
      not String.ends_with?(branch, ".") and
      not String.ends_with?(branch, ".lock")
  end

  def valid_branch?(_branch), do: false

  @doc "Next GDD stage after a positively settled stage, or nil after `publish`."
  @spec next_stage(String.t()) :: String.t() | nil
  def next_stage("implement"), do: "simplify"
  def next_stage("simplify"), do: "review"
  def next_stage("review"), do: "gates"
  def next_stage("gates"), do: "publish"
  def next_stage(_stage), do: nil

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
          room = Command.lock_room!(UUID.string(room_bin))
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

  @doc "The ordered GDD stage list."
  @spec stage_order() :: [String.t()]
  def stage_order, do: @stage_order

  def enqueue_stage_request!(task, room, stage, cause_event_seq, seed_payload) do
    {kind, access_mode} = stage_request_spec(stage)

    Admission.insert_request!(%{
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

  def latest_stage_consented_paths(task_id, mode_generation) do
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

  def maybe_put_consented_paths(map, paths) when is_list(paths) and paths != [] do
    Map.put(map, "consented_paths", paths)
  end

  def maybe_put_consented_paths(map, _paths), do: map

  def project_repository_metadata(nil), do: %{}

  def project_repository_metadata(project_id) do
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
end
