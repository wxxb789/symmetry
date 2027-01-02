defmodule SymmetryControl.Portal.Workspace do
  @moduledoc """
  Portal Projects & Tasks board, Workroom overview, and in-place human
  relay invitation projections & CAS mutations.
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Archive.Scope
  alias SymmetryControl.Clock
  alias SymmetryControl.Params
  alias SymmetryControl.Repo
  alias SymmetryControl.Runs.Run
  alias SymmetryControl.Tasks
  alias SymmetryControl.UUID
  alias SymmetryControl.Workrooms.Command
  alias SymmetryControl.Workrooms.EventLog
  alias SymmetryControl.Workrooms.RoomAccess

  @default_board_limit 50
  @max_board_limit 200
  @valid_task_states ~w(open in_progress in_review blocked done archived)
  @valid_modes ~w(interactive gdd trigger)
  @valid_profiles ~w(codex claude_code copilot omp pi opencode dsh omo)

  @spec list_board(Credential.t(), map()) :: {:ok, map()} | {:error, atom()}
  def list_board(credential, params \\ %{})

  def list_board(%Credential{kind: :user_session} = credential, params) when is_map(params) do
    with {:ok, team_id} <- Scope.team_id(credential),
         {:ok, filters} <- validate_board_filters(params) do
      team_bin = Ecto.UUID.dump!(team_id)

      projects =
        from(p in "projects",
          where: p.team_id == ^team_bin,
          order_by: [asc: p.name],
          select: %{id: p.id, name: p.name, slug: p.slug}
        )
        |> Repo.all()
        |> Enum.map(&%{"id" => UUID.string(&1.id), "name" => &1.name, "slug" => &1.slug})

      {tasks, has_more, next_cursor} = list_tasks(team_bin, filters, credential.user_id)

      {:ok,
       %{
         "projects" => projects,
         "tasks" => tasks,
         "has_more" => has_more,
         "next_cursor" => next_cursor,
         "workrooms" => list_workrooms(team_bin, filters.q)
       }}
    end
  end

  def list_board(_credential, _params), do: {:error, :forbidden}

  defp list_tasks(team_bin, filters, current_user_id) do
    limit = filters.limit
    offset = filters.offset

    tasks_query =
      from t in "tasks",
        join: p in "projects",
        on: p.id == t.project_id,
        left_join: w in "workrooms",
        on: w.task_id == t.id,
        left_join: u in "users",
        on: u.id == t.driver_user_id,
        where: p.team_id == ^team_bin,
        order_by: [desc: t.updated_at, desc: t.id],
        limit: ^(limit + 1),
        offset: ^offset,
        select: %{
          id: t.id,
          project_id: t.project_id,
          project_slug: p.slug,
          project_name: p.name,
          number: t.number,
          title: t.title,
          state: t.state,
          lock_version: t.lock_version,
          execution_mode: t.execution_mode,
          mode_generation: t.mode_generation,
          driver_user_id: t.driver_user_id,
          driver_name: u.display_name,
          driver_revision: t.driver_revision,
          host_instance_id: t.host_instance_id,
          workroom_id: w.id,
          default_agent_profile: w.default_agent_profile,
          room_seq: w.room_seq,
          updated_at: t.updated_at,
          inserted_at: t.inserted_at
        }

    rows =
      tasks_query
      |> filter_tasks(filters)
      |> Repo.all()

    {page_rows, has_more} =
      if length(rows) > limit,
        do: {Enum.take(rows, limit), true},
        else: {rows, false}

    next_cursor = if has_more, do: Integer.to_string(offset + length(page_rows))

    formatted =
      Enum.map(page_rows, fn row ->
        %{
          "id" => UUID.string(row.id),
          "reference" => "#{String.upcase(row.project_slug)}-#{row.number}",
          "number" => row.number,
          "project_id" => UUID.string(row.project_id),
          "project_slug" => row.project_slug,
          "project_name" => row.project_name,
          "title" => row.title,
          "state" => row.state,
          "lock_version" => row.lock_version || 1,
          "execution_mode" => normalize_mode(row.execution_mode),
          "mode_generation" => row.mode_generation,
          "driver_user_id" => UUID.string(row.driver_user_id),
          "driver_name" => row.driver_name,
          "driver_revision" => row.driver_revision,
          "host_instance_id" => UUID.string(row.host_instance_id),
          "workroom_id" => UUID.string(row.workroom_id),
          "default_agent_profile" => row.default_agent_profile || "codex",
          "room_seq" => row.room_seq || 0,
          "state_version" => row.lock_version || 1,
          "allowed_actions" => allowed_actions(row.state, current_user_id, UUID.string(row.driver_user_id)),
          "updated_at" => Params.iso8601(row.updated_at),
          "inserted_at" => Params.iso8601(row.inserted_at)
        }
      end)

    {formatted, has_more, next_cursor}
  end

  @spec create_task(Credential.t(), map()) :: {:ok, map()} | {:error, atom()}
  def create_task(%Credential{kind: :user_session, user_id: user_id} = credential, attrs) when is_map(attrs) do
    with {:ok, team_id} <- Scope.team_id(credential),
         {:ok, title} <- validate_title(attrs["title"]),
         {:ok, profile} <- validate_profile(attrs["default_agent_profile"]),
         {:ok, contract} <- validate_optional_text(attrs["contract"], 8_000, "contract"),
         {:ok, project} <- resolve_team_project(team_id, attrs["project_id"]) do
      Repo.transaction(fn ->
        %{task: task, workroom: workroom} =
          Tasks.create!(:portal, %{
            project_id: project.id,
            title: title,
            contract: contract,
            driver_user_id: user_id,
            author_user_id: user_id,
            default_agent_profile: profile
          })

        %{
          "id" => task.id,
          "workroom_id" => workroom.id,
          "project_id" => project.id,
          "project_slug" => project.slug,
          "reference" => "#{String.upcase(project.slug)}-#{task.number}",
          "number" => task.number,
          "title" => task.title,
          "state" => task.state,
          "lock_version" => task.lock_version,
          "execution_mode" => "interactive",
          "driver_user_id" => user_id,
          "driver_revision" => task.driver_revision,
          "default_agent_profile" => profile,
          "state_version" => task.lock_version,
          "allowed_actions" => allowed_actions(task.state, user_id, user_id)
        }
      end)
    end
  end

  def create_task(_credential, _attrs), do: {:error, :forbidden}

  @spec update_task_state(Credential.t(), String.t(), map() | String.t()) :: {:ok, map()} | {:error, atom()}
  def update_task_state(credential, task_id, next_state) when is_binary(next_state) do
    update_task_state(credential, task_id, %{"state" => next_state})
  end

  def update_task_state(%Credential{kind: :user_session} = credential, task_id, attrs) when is_map(attrs) do
    next_state = attrs["state"]
    expected_version = attrs["expected_lock_version"]

    with true <- is_binary(next_state) and next_state in @valid_task_states,
         :ok <- validate_required_version(expected_version),
         {:ok, team_id} <- Scope.team_id(credential),
         {:ok, task_bin} <- UUID.dump_canonical(task_id) do
      team_bin = Ecto.UUID.dump!(team_id)

      Repo.transaction(fn ->
        row =
          Repo.one(
            from t in "tasks",
              join: p in "projects",
              on: p.id == t.project_id,
              where: t.id == ^task_bin and p.team_id == ^team_bin,
              select: %{id: t.id, state: t.state, lock_version: t.lock_version},
              lock: "FOR UPDATE"
          )

        cond do
          is_nil(row) ->
            Repo.rollback(:not_found)

          row.lock_version != expected_version ->
            Repo.rollback(:version_conflict)

          true ->
            next_version = (row.lock_version || 1) + 1

            Repo.update_all(
              from(t in "tasks", where: t.id == ^row.id),
              set: [state: next_state, lock_version: next_version, updated_at: Clock.now()]
            )

            %{"id" => task_id, "state" => next_state, "lock_version" => next_version}
        end
      end)
    else
      false -> {:error, :invalid_state}
      :error -> {:error, :not_found}
      {:error, reason} -> {:error, reason}
    end
  end

  def update_task_state(_credential, _task_id, _attrs), do: {:error, :forbidden}

  @spec workroom_overview(Credential.t(), String.t()) :: {:ok, map()} | {:error, atom()}
  def workroom_overview(%Credential{kind: :user_session, user_id: user_id} = credential, workroom_id) do
    with {:ok, team_id} <- Scope.team_id(credential),
         {:ok, room_bin} <- UUID.dump_canonical(workroom_id) do
      team_bin = Ecto.UUID.dump!(team_id)

      row =
        Repo.one(
          from w in "workrooms",
            join: p in "projects",
            on: p.id == w.project_id,
            left_join: t in "tasks",
            on: t.id == w.task_id,
            left_join: u in "users",
            on: u.id == t.driver_user_id,
            left_join: i in "instances",
            on: i.id == t.host_instance_id,
            left_join: wt in "worktrees",
            on: wt.id == t.worktree_id,
            where: w.id == ^room_bin and p.team_id == ^team_bin,
            select: %{
              workroom_id: w.id,
              task_id: t.id,
              project_id: w.project_id,
              project_slug: p.slug,
              number: t.number,
              title: t.title,
              state: t.state,
              execution_mode: t.execution_mode,
              mode_generation: t.mode_generation,
              driver_user_id: t.driver_user_id,
              driver_name: u.display_name,
              driver_revision: t.driver_revision,
              host_instance_id: t.host_instance_id,
              host_hostname: i.hostname,
              worktree_id: t.worktree_id,
              worktree_path: wt.display_path,
              default_agent_profile: w.default_agent_profile,
              room_lock_version: w.lock_version
            }
        )

      case row do
        nil ->
          {:error, :not_found}

        found ->
          {:ok,
           %{
             "workroom_id" => UUID.string(found.workroom_id),
             "task_id" => UUID.string(found.task_id),
             "project_id" => UUID.string(found.project_id),
             "project_slug" => found.project_slug,
             "reference" =>
               if(found.number,
                 do: "#{String.upcase(found.project_slug)}-#{found.number}",
                 else: String.slice(workroom_id, 0, 8)
               ),
             "title" => found.title || "Workroom",
             "state" => found.state || "open",
             "execution_mode" => normalize_mode(found.execution_mode),
             "mode_generation" => found.mode_generation || 1,
             "driver_user_id" => UUID.string(found.driver_user_id),
             "driver_name" => found.driver_name,
             "driver_revision" => found.driver_revision || 1,
             "state_version" => found.room_lock_version || 1,
             "allowed_actions" => allowed_actions(found.state, user_id, UUID.string(found.driver_user_id)),
             "host_instance_id" => UUID.string(found.host_instance_id),
             "host_hostname" => found.host_hostname,
             "worktree_id" => UUID.string(found.worktree_id),
             "worktree_path" => found.worktree_path,
             "default_agent_profile" => found.default_agent_profile || "codex",
             "relay_transfers" => active_relays(found.task_id),
             "teammates" => team_members(team_bin),
             "owned_instances" => user_instances(user_id),
             "gdd_stage_subject_oid" => latest_gdd_subject_oid(found.task_id),
             "active_runs" => room_active_runs(found.workroom_id),
             "pending_approvals" => room_pending_approvals(found.workroom_id)
           }}
      end
    else
      :error -> {:error, :not_found}
      {:error, reason} -> {:error, reason}
    end
  end

  def workroom_overview(_credential, _workroom_id), do: {:error, :forbidden}

  @doc """
  P2-04: Durable team-scoped, user-ID-targeted in-place human relay invitation.
  Records a sequenced `relay_state` room event (`state: "invited"`) and a targeted
  `user_inbox_items` entry for the invited teammate WITHOUT posting an agent-targeting
  `@mention` prompt and WITHOUT transferring driver authority (driver only changes via CAS).
  """
  @spec relay_invite(Credential.t(), String.t(), map()) :: {:ok, map()} | {:error, atom()}
  def relay_invite(%Credential{kind: :user_session, user_id: actor_id} = credential, workroom_id, attrs)
      when is_map(attrs) do
    with {:ok, team_id} <- Scope.team_id(credential),
         {:ok, room_uuid} <- UUID.canonical_cast(workroom_id),
         {:ok, target_user_uuid} <- UUID.canonical_cast(attrs["target_user_id"]),
         {:ok, note} <- validate_optional_text(attrs["note"], 1_000, "note") do
      team_bin = Ecto.UUID.dump!(team_id)
      target_bin = Ecto.UUID.dump!(target_user_uuid)
      client_cmd_id = if is_binary(attrs["client_command_id"]), do: String.slice(attrs["client_command_id"], 0, 128)

      result =
        Command.run(
          {:workroom, room_uuid},
          credential,
          "relay_invite",
          %{
            actor_user_id: actor_id,
            client_command_id: client_cmd_id,
            digest: %{"workroom_id" => room_uuid, "target_user_id" => target_user_uuid, "note" => note}
          },
          fn ctx -> RoomAccess.authorize_room_member!(ctx.room, credential) end,
          fn ctx -> apply_relay_invite(ctx.room, actor_id, target_user_uuid, target_bin, team_bin, note) end
        )

      case result do
        {:ok, receipt} ->
          {:ok, receipt}

        {:error, :workroom_not_found} ->
          {:error, :not_found}

        {:error, :unauthorized} ->
          {:error, :not_found}

        {:error, reason} ->
          {:error, reason}
      end
    else
      :error -> {:error, :invalid_request}
      {:error, reason} -> {:error, reason}
    end
  end

  def relay_invite(_credential, _workroom_id, _attrs), do: {:error, :forbidden}

  defp active_relays(nil), do: []

  defp active_relays(task_bin) do
    now = Clock.now()

    from(r in "worktree_relay_transfers",
      join: ti in "instances",
      on: ti.id == r.target_instance_id,
      join: tu in "users",
      on: tu.id == ti.owner_user_id,
      where:
        r.task_id == ^task_bin and r.state in ["staged", "consented", "reserved"] and
          r.expires_at > ^now,
      order_by: [desc: r.inserted_at],
      limit: 5,
      select: %{
        id: r.id,
        candidate_oid: r.candidate_oid,
        file_manifest_sha256: r.file_manifest_sha256,
        manifest: r.manifest,
        excluded_paths: r.excluded_paths,
        target_instance_id: r.target_instance_id,
        target_hostname: ti.hostname,
        target_owner_user_id: ti.owner_user_id,
        target_owner_name: tu.display_name,
        state: r.state,
        expires_at: r.expires_at
      }
    )
    |> Repo.all()
    |> Enum.map(fn r ->
      %{
        "transfer_id" => UUID.string(r.id),
        "candidate_oid" => r.candidate_oid,
        "file_manifest_sha256" => r.file_manifest_sha256,
        "manifest" => r.manifest,
        "excluded_paths" => r.excluded_paths || [],
        "target_instance_id" => UUID.string(r.target_instance_id),
        "target_hostname" => r.target_hostname,
        "target_owner_user_id" => UUID.string(r.target_owner_user_id),
        "target_owner_name" => r.target_owner_name || "Member",
        "state" => r.state,
        "expires_at" => Params.iso8601(r.expires_at)
      }
    end)
  end

  defp team_members(team_bin) do
    from(u in "users",
      where: u.team_id == ^team_bin and is_nil(u.disabled_at),
      order_by: [asc: u.display_name],
      limit: 200,
      select: %{id: u.id, display_name: u.display_name, email: u.email}
    )
    |> Repo.all()
    |> Enum.map(fn u ->
      %{"id" => UUID.string(u.id), "display_name" => u.display_name || u.email || "Member", "email" => u.email}
    end)
  end

  defp user_instances(user_id) do
    user_bin = Ecto.UUID.dump!(user_id)

    instances =
      Repo.all(
        from(i in "instances",
          where: i.owner_user_id == ^user_bin and i.status == "active" and is_nil(i.revoked_at),
          order_by: [asc: i.hostname],
          limit: 20,
          select: %{id: i.id, hostname: i.hostname, os: i.os, arch: i.arch}
        )
      )

    instance_bins = Enum.map(instances, & &1.id)

    worktrees =
      if instance_bins == [] do
        []
      else
        ranked =
          from(w in "worktrees",
            where:
              w.instance_id in ^instance_bins and not is_nil(w.local_worktree_id) and
                fragment("? ~ '^[0-9a-f]{64}$'", w.local_worktree_id),
            select: %{
              instance_id: w.instance_id,
              worktree_id: w.id,
              local_worktree_id: w.local_worktree_id,
              display_path: w.display_path,
              reported_at: w.reported_at,
              rank:
                fragment(
                  "row_number() OVER (PARTITION BY ? ORDER BY ? ASC, ? ASC)",
                  w.instance_id,
                  w.display_path,
                  w.id
                )
            }
          )

        from(r in subquery(ranked), where: r.rank <= 50, order_by: [asc: r.display_path, asc: r.worktree_id])
        |> Repo.all()
        |> Enum.group_by(& &1.instance_id)
      end

    Enum.map(instances, fn i ->
      entries =
        worktrees
        |> Map.get(i.id, [])
        |> Enum.map(fn w ->
          %{
            "worktree_id" => UUID.string(w.worktree_id),
            "local_worktree_id" => w.local_worktree_id,
            "display_path" => w.display_path,
            "reported_at" => Params.iso8601(w.reported_at)
          }
        end)

      %{
        "instance_id" => UUID.string(i.id),
        "hostname" => i.hostname,
        "os" => i.os,
        "arch" => i.arch,
        "worktrees" => entries
      }
    end)
  end

  defp latest_gdd_subject_oid(nil), do: nil

  defp latest_gdd_subject_oid(task_bin) do
    Repo.one(
      from g in "gdd_stage_intents",
        where: g.task_id == ^task_bin,
        order_by: [desc: g.inserted_at],
        limit: 1,
        select: g.subject_commit_oid
    )
  end

  defp room_active_runs(room_bin) do
    from(r in "runs",
      join: e in "execution_requests",
      on: e.id == r.execution_request_id,
      where: e.workroom_id == ^room_bin and r.state in ^Run.active_states(),
      order_by: [asc: r.inserted_at],
      limit: 32,
      select: %{
        run_id: r.id,
        access_mode: r.access_mode,
        agent_profile: e.target_agent_profile,
        active_turn_id: r.active_turn_id,
        state: r.state
      }
    )
    |> Repo.all()
    |> Enum.map(fn row ->
      %{
        "run_id" => UUID.string(row.run_id),
        "access_mode" => row.access_mode,
        "agent_profile" => row.agent_profile,
        "active_turn_id" => row.active_turn_id,
        "state" => row.state
      }
    end)
  end

  defp room_pending_approvals(room_bin) do
    from(a in "approval_requests",
      where: a.workroom_id == ^room_bin and a.status == "pending",
      order_by: [desc: a.requested_at],
      limit: 20,
      select: %{
        id: a.id,
        run_id: a.run_id,
        turn_id: a.turn_id,
        status: a.status,
        payload: a.payload,
        requested_at: a.requested_at
      }
    )
    |> Repo.all()
    |> Enum.map(fn row ->
      %{
        "approval_id" => UUID.string(row.id),
        "run_id" => UUID.string(row.run_id),
        "turn_id" => row.turn_id,
        "status" => row.status,
        "payload" => row.payload || %{},
        "requested_at" => Params.iso8601(row.requested_at)
      }
    end)
  end

  defp validate_board_filters(params) do
    with {:ok, project_bin} <- parse_optional_uuid_bin(params["project_id"]),
         {:ok, state} <- parse_optional_enum(params["state"], @valid_task_states),
         {:ok, mode} <- parse_optional_enum(params["mode"], @valid_modes),
         {:ok, q} <- parse_optional_query(params["q"]),
         {:ok, offset} <- Params.parse_non_neg_int(params["cursor"], 0),
         {:ok, limit} <- parse_bounded_limit(params["limit"], @default_board_limit, @max_board_limit) do
      {:ok, %{project_bin: project_bin, state: state, mode: mode, q: q, offset: offset, limit: limit}}
    end
  end

  defp parse_optional_uuid_bin(nil), do: {:ok, nil}
  defp parse_optional_uuid_bin(""), do: {:ok, nil}

  defp parse_optional_uuid_bin(val) do
    case UUID.dump_canonical(val) do
      {:ok, bin} -> {:ok, bin}
      :error -> {:error, :invalid_param}
    end
  end

  defp parse_optional_enum(nil, _allowed), do: {:ok, nil}
  defp parse_optional_enum("", _allowed), do: {:ok, nil}

  defp parse_optional_enum(val, allowed) when is_binary(val) do
    if val in allowed, do: {:ok, val}, else: {:error, :invalid_param}
  end

  defp parse_optional_enum(_, _allowed), do: {:error, :invalid_param}

  defp parse_optional_query(nil), do: {:ok, nil}
  defp parse_optional_query(""), do: {:ok, nil}

  defp parse_optional_query(val) when is_binary(val) do
    trimmed = String.trim(val)

    cond do
      trimmed == "" -> {:ok, nil}
      String.length(trimmed) <= 240 -> {:ok, trimmed}
      true -> {:error, :invalid_param}
    end
  end

  defp parse_optional_query(_), do: {:error, :invalid_param}

  defp parse_bounded_limit(nil, default, _max), do: {:ok, default}
  defp parse_bounded_limit("", default, _max), do: {:ok, default}

  defp parse_bounded_limit(val, _default, max) do
    with {:ok, n} <- Params.parse_pg_pos_int(val, max) do
      {:ok, min(n, max)}
    end
  end

  defp filter_tasks(query, filters) do
    query
    |> maybe_filter_project(filters.project_bin)
    |> maybe_filter_state(filters.state)
    |> maybe_filter_mode(filters.mode)
    |> maybe_filter_search(filters.q)
  end

  defp maybe_filter_project(query, nil), do: query
  defp maybe_filter_project(query, bin), do: where(query, [t], t.project_id == ^bin)
  defp maybe_filter_state(query, nil), do: query
  defp maybe_filter_state(query, val), do: where(query, [t], t.state == ^val)
  defp maybe_filter_mode(query, "interactive"), do: where(query, [t], t.execution_mode == "interactive")
  defp maybe_filter_mode(query, "gdd"), do: where(query, [t], t.execution_mode == "gdd")
  defp maybe_filter_mode(query, "trigger"), do: where(query, [t], t.execution_mode == "trigger")
  defp maybe_filter_mode(query, nil), do: query

  # P2-06: Match BOTH task title AND canonical reference (e.g. `SYM-142` or `#142`).
  defp maybe_filter_search(query, nil), do: query

  defp maybe_filter_search(query, trimmed) do
    pattern = "%#{String.replace(trimmed, ~r/[%_\\]/, "\\\\\\0")}%"

    where(
      query,
      [t, p],
      ilike(t.title, ^pattern) or
        ilike(fragment("upper(?) || '-' || ?::text", p.slug, t.number), ^pattern)
    )
  end

  defp list_workrooms(team_bin, q) do
    base =
      from(w in "workrooms",
        join: p in "projects",
        on: p.id == w.project_id,
        left_join: t in "tasks",
        on: t.id == w.task_id,
        where: p.team_id == ^team_bin,
        order_by: [desc: w.updated_at],
        limit: 40,
        select: %{
          id: w.id,
          task_id: w.task_id,
          project_slug: p.slug,
          number: t.number,
          title: t.title,
          default_agent_profile: w.default_agent_profile,
          execution_mode: t.execution_mode,
          room_seq: w.room_seq,
          updated_at: w.updated_at
        }
      )

    query =
      if is_binary(q) do
        pattern = "%#{String.replace(q, ~r/[%_\\]/, "\\\\\\0")}%"

        where(
          base,
          [w, p, t],
          ilike(coalesce(t.title, ""), ^pattern) or
            ilike(fragment("upper(?) || '-' || coalesce(?::text, '')", p.slug, t.number), ^pattern)
        )
      else
        base
      end

    query
    |> Repo.all()
    |> Enum.map(fn w ->
      %{
        "id" => UUID.string(w.id),
        "task_id" => UUID.string(w.task_id),
        "reference" =>
          if(w.number,
            do: "#{String.upcase(w.project_slug)}-#{w.number}",
            else: String.slice(UUID.string(w.id) || "", 0, 8)
          ),
        "title" => w.title || "Ad-hoc workroom",
        "harness" => harness_code(w.default_agent_profile),
        "execution_mode" => normalize_mode(w.execution_mode),
        "room_seq" => w.room_seq || 0,
        "state" => if((w.execution_mode || "interactive") == "interactive", do: "idle", else: "attention"),
        "updated_at" => Params.iso8601(w.updated_at)
      }
    end)
  end

  defp validate_title(title) when is_binary(title) do
    trimmed = String.trim(title)

    # Code points, as the request schema's maxLength counts them.
    if trimmed != "" and length(String.codepoints(trimmed)) <= 240,
      do: {:ok, trimmed},
      else: {:error, {:invalid_field, "title", "invalid_title"}}
  end

  defp validate_title(_), do: {:error, {:invalid_field, "title", "invalid_title"}}

  defp validate_profile(nil), do: {:ok, "codex"}
  defp validate_profile(""), do: {:ok, "codex"}
  defp validate_profile(p) when p in @valid_profiles, do: {:ok, p}
  defp validate_profile(_), do: {:error, {:invalid_field, "default_agent_profile", "invalid_agent_profile"}}

  defp apply_relay_invite(room, actor_id, target_user_xuuid, target_bin, team_bin, note) do
    invitee =
      Repo.one(
        from u in "users",
          where: u.id == ^target_bin and u.team_id == ^team_bin and is_nil(u.disabled_at),
          select: %{id: u.id, display_name: u.display_name, email: u.email}
      )

    if is_nil(invitee), do: Repo.rollback(:teammate_not_found)

    event =
      EventLog.append!(room, %{
        kind: "relay_state",
        author_kind: "user",
        author_user_id: actor_id,
        payload: %{
          "relay_kind" => "in_place_invite",
          "state" => "invited",
          "relayed_from_user_id" => actor_id,
          "invited_user_id" => target_user_xuuid,
          "invited_display_name" => invitee.display_name || invitee.email || "Teammate",
          "body" =>
            if(note == "",
              do: "Invited #{invitee.display_name || "teammate"} for in-place relay (driver unchanged until CAS).",
              else: note
            )
        }
      })

    Repo.insert_all(
      "user_inbox_items",
      [
        %{
          id: Ecto.UUID.dump!(Ecto.UUID.generate()),
          user_id: target_bin,
          workroom_id: Ecto.UUID.dump!(room.id),
          thread_id: nil,
          event_seq: event["seq"],
          kind: "human_relay_invite",
          inserted_at: Clock.now()
        }
      ],
      on_conflict: :nothing
    )

    receipt = %{
      "workroom_id" => room.id,
      "event_seq" => event["seq"],
      "invited_user_id" => target_user_xuuid,
      "invited_display_name" => invitee.display_name || invitee.email || "Teammate",
      "state" => "invited",
      "driver_transferred" => false
    }

    {receipt, [{:event, event}]}
  end

  defp validate_optional_text(nil, _max, _field), do: {:ok, ""}

  defp validate_optional_text(val, max, _field) when is_binary(val) do
    {:ok, String.slice(String.trim(val), 0, max)}
  end

  defp validate_optional_text(_val, _max, field), do: {:error, {:invalid_field, field, "invalid_request"}}

  # P2-07: Require explicit integer CAS `expected_lock_version` on portal task state mutations.
  defp validate_required_version(v) when is_integer(v) and v >= 0, do: :ok
  defp validate_required_version(_), do: {:error, :invalid_version}

  # P2-07: Distinguish omitted `project_id` (`nil` / `""`) from invalid non-string or non-UUID values.
  defp resolve_team_project(team_id, nil), do: default_team_project(team_id)
  defp resolve_team_project(team_id, ""), do: default_team_project(team_id)

  defp resolve_team_project(team_id, project_id) when is_binary(project_id) do
    case UUID.dump_canonical(project_id) do
      {:ok, bin} ->
        case Repo.one(
               from p in "projects",
                 where: p.id == ^bin and p.team_id == type(^team_id, :binary_id),
                 select: %{id: p.id, slug: p.slug}
             ) do
          nil -> {:error, :project_not_found}
          p -> {:ok, %{bin: p.id, id: UUID.string(p.id), slug: p.slug}}
        end

      :error ->
        {:error, :invalid_param}
    end
  end

  defp resolve_team_project(_team_id, _non_string), do: {:error, :invalid_param}

  defp default_team_project(team_id) do
    case Repo.one(
           from p in "projects",
             where: p.team_id == type(^team_id, :binary_id),
             order_by: [asc: p.inserted_at],
             limit: 1,
             select: %{id: p.id, slug: p.slug}
         ) do
      nil -> {:error, :project_not_found}
      p -> {:ok, %{bin: p.id, id: UUID.string(p.id), slug: p.slug}}
    end
  end

  defp normalize_mode("gdd"), do: "gdd"
  defp normalize_mode("trigger"), do: "trigger"
  defp normalize_mode(_), do: "interactive"

  @active_task_states ~w(open in_progress in_review blocked)
  @switching_task_states ~w(open in_progress)
  @cancellable_task_states ~w(open in_progress in_review)

  defp allowed_actions(state, current_user_id, driver_user_id) do
    state = state || "open"

    %{
      "can_takeover" => state in @active_task_states,
      "can_switch_agent" => state in @switching_task_states,
      "can_cancel" => state in @cancellable_task_states,
      "can_update_state" => state != "archived",
      "is_driver" => is_binary(driver_user_id) and driver_user_id == current_user_id,
      "disabled_reason" => disabled_reason(state)
    }
  end

  defp disabled_reason("archived"), do: "task_archived"
  defp disabled_reason("done"), do: "task_done"
  defp disabled_reason(_state), do: nil

  defp harness_code("claude_code"), do: "CC"
  defp harness_code("copilot"), do: "CP"
  defp harness_code("omp"), do: "OMP"
  defp harness_code(_), do: "CX"
end
