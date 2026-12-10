defmodule SymmetryControl.Portal.Workspace do
  @moduledoc """
  Portal Inbox, Projects & Tasks board, and Workroom overview projections.
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Archive.MemoryNote
  alias SymmetryControl.Archive.Scope
  alias SymmetryControl.Portal
  alias SymmetryControl.Repo
  alias SymmetryControl.Workrooms

  @max_rows 200
  @valid_task_states ~w(open in_progress in_review blocked done archived)

  @spec list_inbox(Credential.t()) :: {:ok, map()} | {:error, :forbidden}
  def list_inbox(%Credential{kind: :user_session, user_id: user_id} = credential) do
    with {:ok, team_id} <- Scope.team_id(credential) do
      project_ids = Scope.project_ids(team_id)

      thread_items =
        case Workrooms.list_inbox(credential, limit: 50) do
          {:ok, rows} -> rows
          _ -> []
        end

      approvals = pending_approvals(project_ids)
      attention = attention_execution_items(project_ids)
      relays = pending_relays(project_ids)
      conflicts = pending_dream_conflicts(project_ids)

      {:ok,
       %{
         "items" =>
           Enum.sort_by(
             approvals ++ attention ++ relays ++ conflicts ++ Enum.map(thread_items, &format_thread_inbox/1),
             & &1["occurred_at"],
             :desc
           ),
         "counts" => %{
           "total" => length(approvals) + length(attention) + length(relays) + length(conflicts) + length(thread_items),
           "approvals" => length(approvals),
           "attention" => length(attention),
           "relays" => length(relays),
           "conflicts" => length(conflicts),
           "threads" => length(thread_items)
         },
         "user_id" => user_id
       }}
    end
  end

  def list_inbox(_credential), do: {:error, :forbidden}

  @spec list_board(Credential.t(), map()) :: {:ok, map()} | {:error, :forbidden}
  def list_board(credential, params \\ %{})

  def list_board(%Credential{kind: :user_session} = credential, params) do
    with {:ok, team_id} <- Scope.team_id(credential) do
      projects =
        from(p in "projects",
          where: p.team_id == type(^team_id, :binary_id),
          order_by: [asc: p.name],
          select: %{id: p.id, name: p.name, slug: p.slug}
        )
        |> Repo.all()
        |> Enum.map(&%{"id" => Portal.uuid_str(&1.id), "name" => &1.name, "slug" => &1.slug})

      project_bins = Enum.map(projects, &Ecto.UUID.dump!(&1["id"]))

      tasks = list_tasks(project_bins, params)

      {:ok, %{"projects" => projects, "tasks" => tasks, "workrooms" => list_workrooms(project_bins)}}
    end
  end

  def list_board(_credential, _params), do: {:error, :forbidden}

  defp list_tasks([], _params), do: []

  defp list_tasks(project_bins, params) do
    tasks_query =
      from t in "tasks",
        left_join: w in "workrooms",
        on: w.task_id == t.id,
        left_join: p in "projects",
        on: p.id == t.project_id,
        left_join: u in "users",
        on: u.id == t.driver_user_id,
        where: t.project_id in ^project_bins,
        order_by: [desc: t.updated_at],
        limit: @max_rows,
        select: %{
          id: t.id,
          project_id: t.project_id,
          project_slug: p.slug,
          project_name: p.name,
          number: t.number,
          title: t.title,
          state: t.state,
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

    tasks_query
    |> filter_tasks(params)
    |> Repo.all()
    |> Enum.map(fn row ->
      %{
        "id" => Portal.uuid_str(row.id),
        "reference" => "#{String.upcase(row.project_slug || "SYM")}-#{row.number}",
        "number" => row.number,
        "project_id" => Portal.uuid_str(row.project_id),
        "project_slug" => row.project_slug,
        "project_name" => row.project_name,
        "title" => row.title,
        "state" => row.state,
        "execution_mode" => normalize_mode(row.execution_mode),
        "mode_generation" => row.mode_generation,
        "driver_user_id" => Portal.uuid_str(row.driver_user_id),
        "driver_name" => row.driver_name,
        "driver_revision" => row.driver_revision,
        "host_instance_id" => Portal.uuid_str(row.host_instance_id),
        "workroom_id" => Portal.uuid_str(row.workroom_id),
        "default_agent_profile" => row.default_agent_profile || "codex",
        "room_seq" => row.room_seq || 0,
        "updated_at" => Portal.iso(row.updated_at),
        "inserted_at" => Portal.iso(row.inserted_at)
      }
    end)
  end

  @spec create_task(Credential.t(), map()) :: {:ok, map()} | {:error, atom()}
  def create_task(%Credential{kind: :user_session, user_id: user_id} = credential, attrs) do
    title = String.trim(to_string(attrs["title"] || ""))
    profile = attrs["default_agent_profile"] || "codex"
    contract = to_string(attrs["contract"] || "")

    with {:ok, team_id} <- Scope.team_id(credential),
         true <- title != "" and byte_size(title) <= 240,
         {:ok, project} <- resolve_team_project(team_id, attrs["project_id"]) do
      Repo.transaction(fn ->
        Repo.one!(from p in "projects", where: p.id == ^project.bin, select: p.id, lock: "FOR UPDATE")

        number =
          from(t in "tasks", where: t.project_id == ^project.bin, select: max(t.number))
          |> Repo.one()
          |> Kernel.||(0)
          |> Kernel.+(1)

        task_id = Ecto.UUID.generate()
        workroom_id = Ecto.UUID.generate()
        now = DateTime.utc_now()

        Repo.insert_all("tasks", [
          %{
            id: Ecto.UUID.dump!(task_id),
            project_id: project.bin,
            number: number,
            title: title,
            state: "open",
            execution_mode: "interactive",
            mode_generation: 1,
            driver_user_id: Ecto.UUID.dump!(user_id),
            driver_revision: 1,
            current_contract_rev: 1,
            lock_version: 1,
            inserted_at: now,
            updated_at: now
          }
        ])

        if contract != "" do
          Repo.insert_all("task_contract_revisions", [
            %{
              id: Ecto.UUID.dump!(Ecto.UUID.generate()),
              task_id: Ecto.UUID.dump!(task_id),
              revision: 1,
              body: String.slice(contract, 0, 8_000),
              authored_by_user_id: Ecto.UUID.dump!(user_id),
              inserted_at: now
            }
          ])
        end

        Repo.insert_all("workrooms", [
          %{
            id: Ecto.UUID.dump!(workroom_id),
            project_id: project.bin,
            task_id: Ecto.UUID.dump!(task_id),
            room_seq: 0,
            redaction_version: 0,
            epoch_id: 0,
            epoch_kind: "human",
            agent_hops_remaining: 3,
            max_agent_hops: 3,
            default_agent_profile: profile,
            lock_version: 1,
            inserted_at: now,
            updated_at: now
          }
        ])

        %{
          "id" => task_id,
          "workroom_id" => workroom_id,
          "project_id" => project.id,
          "project_slug" => project.slug,
          "reference" => "#{String.upcase(project.slug)}-#{number}",
          "number" => number,
          "title" => title,
          "state" => "open",
          "execution_mode" => "co_working",
          "driver_user_id" => user_id,
          "driver_revision" => 1,
          "default_agent_profile" => profile
        }
      end)
    else
      false -> {:error, :invalid_title}
      {:error, reason} -> {:error, reason}
    end
  end

  def create_task(_credential, _attrs), do: {:error, :forbidden}

  @spec update_task_state(Credential.t(), String.t(), String.t()) :: {:ok, map()} | {:error, atom()}
  def update_task_state(%Credential{kind: :user_session} = credential, task_id, next_state) do
    with true <- next_state in @valid_task_states,
         {:ok, team_id} <- Scope.team_id(credential),
         {:ok, task_bin} <- Ecto.UUID.dump(task_id) do
      project_bins = team_id |> Scope.project_ids() |> Enum.map(&Ecto.UUID.dump!/1)

      case Repo.update_all(
             from(t in "tasks", where: t.id == ^task_bin and t.project_id in ^project_bins),
             set: [state: next_state, updated_at: DateTime.utc_now()]
           ) do
        {1, _} -> {:ok, %{"id" => task_id, "state" => next_state}}
        _ -> {:error, :not_found}
      end
    else
      false -> {:error, :invalid_state}
      :error -> {:error, :not_found}
      {:error, reason} -> {:error, reason}
    end
  end

  def update_task_state(_credential, _task_id, _next_state), do: {:error, :forbidden}

  @spec workroom_overview(Credential.t(), String.t()) :: {:ok, map()} | {:error, atom()}
  def workroom_overview(%Credential{kind: :user_session} = credential, workroom_id) do
    with {:ok, team_id} <- Scope.team_id(credential),
         {:ok, room_bin} <- Ecto.UUID.dump(workroom_id) do
      project_bins = team_id |> Scope.project_ids() |> Enum.map(&Ecto.UUID.dump!/1)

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
            where: w.id == ^room_bin and w.project_id in ^project_bins,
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
              default_agent_profile: w.default_agent_profile
            }
        )

      case row do
        nil ->
          {:error, :not_found}

        found ->
          {:ok,
           %{
             "workroom_id" => Portal.uuid_str(found.workroom_id),
             "task_id" => Portal.uuid_str(found.task_id),
             "project_id" => Portal.uuid_str(found.project_id),
             "project_slug" => found.project_slug,
             "reference" =>
               if(found.number,
                 do: "#{String.upcase(found.project_slug || "SYM")}-#{found.number}",
                 else: String.slice(workroom_id, 0, 8)
               ),
             "title" => found.title || "Workroom",
             "state" => found.state || "open",
             "execution_mode" => normalize_mode(found.execution_mode),
             "mode_generation" => found.mode_generation || 1,
             "driver_user_id" => Portal.uuid_str(found.driver_user_id),
             "driver_name" => found.driver_name,
             "driver_revision" => found.driver_revision || 1,
             "host_instance_id" => Portal.uuid_str(found.host_instance_id),
             "host_hostname" => found.host_hostname,
             "default_agent_profile" => found.default_agent_profile || "codex",
             "relay_transfers" => active_relays(found.task_id),
             "teammates" => team_members(team_id)
           }}
      end
    else
      :error -> {:error, :not_found}
      {:error, reason} -> {:error, reason}
    end
  end

  def workroom_overview(_credential, _workroom_id), do: {:error, :forbidden}

  defp active_relays(nil), do: []

  defp active_relays(task_bin) do
    from(r in "worktree_relay_transfers",
      where: r.task_id == ^task_bin and r.state in ["staged", "consented", "reserved"],
      order_by: [desc: r.inserted_at],
      limit: 5,
      select: %{
        id: r.id,
        candidate_oid: r.candidate_oid,
        file_manifest_sha256: r.file_manifest_sha256,
        manifest: r.manifest,
        excluded_paths: r.excluded_paths,
        target_instance_id: r.target_instance_id,
        state: r.state,
        expires_at: r.expires_at
      }
    )
    |> Repo.all()
    |> Enum.map(fn r ->
      %{
        "transfer_id" => Portal.uuid_str(r.id),
        "candidate_oid" => r.candidate_oid,
        "file_manifest_sha256" => r.file_manifest_sha256,
        "manifest" => r.manifest || %{},
        "excluded_paths" => r.excluded_paths || [],
        "target_instance_id" => Portal.uuid_str(r.target_instance_id),
        "state" => r.state,
        "expires_at" => Portal.iso(r.expires_at)
      }
    end)
  end

  defp team_members(team_id) do
    from(u in "users",
      where: u.team_id == type(^team_id, :binary_id) and is_nil(u.disabled_at),
      order_by: [asc: u.display_name],
      select: %{id: u.id, display_name: u.display_name, email: u.email}
    )
    |> Repo.all()
    |> Enum.map(fn u ->
      %{"id" => Portal.uuid_str(u.id), "display_name" => u.display_name || u.email || "Member", "email" => u.email}
    end)
  end

  defp pending_approvals([]), do: []

  defp pending_approvals(project_ids) do
    bins = Enum.map(project_ids, &Ecto.UUID.dump!/1)

    from(a in "approval_requests",
      join: w in "workrooms",
      on: w.id == a.workroom_id,
      left_join: t in "tasks",
      on: t.id == w.task_id,
      where: w.project_id in ^bins and a.status == "pending",
      order_by: [desc: a.requested_at],
      limit: 50,
      select: %{id: a.id, workroom_id: a.workroom_id, title: t.title, payload: a.payload, requested_at: a.requested_at}
    )
    |> Repo.all()
    |> Enum.map(fn row ->
      payload = row.payload || %{}
      tool_name = payload["tool_name"] || payload["tool"] || "tool"

      %{
        "id" => "approval:#{Portal.uuid_str(row.id)}",
        "kind" => "pending_approval",
        "title" => "Approval needed · #{tool_name}",
        "detail" => row.title || "Workroom tool prompt awaiting driver decision",
        "href" => "/portal/workrooms/#{Portal.uuid_str(row.workroom_id)}",
        "workroom_id" => Portal.uuid_str(row.workroom_id),
        "severity" => "attention",
        "occurred_at" => Portal.iso(row.requested_at)
      }
    end)
  end

  defp attention_execution_items([]), do: []

  defp attention_execution_items(project_ids) do
    bins = Enum.map(project_ids, &Ecto.UUID.dump!/1)

    steer_unknown =
      from(e in "execution_requests",
        join: w in "workrooms",
        on: w.id == e.workroom_id,
        left_join: t in "tasks",
        on: t.id == w.task_id,
        where: w.project_id in ^bins and e.disposition == "steer_unknown" and e.state in ["pending", "running"],
        order_by: [desc: e.updated_at],
        limit: 50,
        select: %{
          id: e.id,
          workroom_id: e.workroom_id,
          disposition: e.disposition,
          target_agent_profile: e.target_agent_profile,
          title: t.title,
          updated_at: e.updated_at
        }
      )
      |> Repo.all()
      |> Enum.map(fn row ->
        %{
          "id" => "exec:#{Portal.uuid_str(row.id)}",
          "kind" => row.disposition,
          "title" => "#{row.disposition} · #{row.target_agent_profile || "agent"}",
          "detail" => row.title || "Execution requires operator review",
          "href" => "/portal/workrooms/#{Portal.uuid_str(row.workroom_id)}",
          "workroom_id" => Portal.uuid_str(row.workroom_id),
          "severity" => "attention",
          "occurred_at" => Portal.iso(row.updated_at)
        }
      end)

    held_drafts =
      from(h in "held_drafts",
        join: w in "workrooms",
        on: w.id == h.workroom_id,
        left_join: t in "tasks",
        on: t.id == w.task_id,
        where: w.project_id in ^bins and h.state == "held_for_human",
        order_by: [desc: h.updated_at],
        limit: 50,
        select: %{id: h.id, workroom_id: h.workroom_id, event_seq: h.event_seq, title: t.title, updated_at: h.updated_at}
      )
      |> Repo.all()
      |> Enum.map(fn row ->
        %{
          "id" => "held:#{Portal.uuid_str(row.id)}",
          "kind" => "held_for_human",
          "title" => "held_for_human · seq ##{row.event_seq}",
          "detail" => row.title || "Draft held for human review after missed room events",
          "href" => "/portal/workrooms/#{Portal.uuid_str(row.workroom_id)}",
          "workroom_id" => Portal.uuid_str(row.workroom_id),
          "severity" => "attention",
          "occurred_at" => Portal.iso(row.updated_at)
        }
      end)

    steer_unknown ++ held_drafts
  end

  defp pending_relays([]), do: []

  defp pending_relays(project_ids) do
    bins = Enum.map(project_ids, &Ecto.UUID.dump!/1)

    from(r in "worktree_relay_transfers",
      join: t in "tasks",
      on: t.id == r.task_id,
      where: t.project_id in ^bins and r.state in ["staged", "consented"],
      order_by: [desc: r.inserted_at],
      limit: 30,
      select: %{
        id: r.id,
        workroom_id: r.workroom_id,
        title: t.title,
        candidate_oid: r.candidate_oid,
        state: r.state,
        inserted_at: r.inserted_at
      }
    )
    |> Repo.all()
    |> Enum.map(fn row ->
      %{
        "id" => "relay:#{Portal.uuid_str(row.id)}",
        "kind" => "incoming_relay",
        "title" => "Relay #{row.state} · #{String.slice(row.candidate_oid || "", 0, 8)}",
        "detail" => row.title || "Worktree snapshot relay ready for consent",
        "href" => "/portal/workrooms/#{Portal.uuid_str(row.workroom_id)}?tab=participants",
        "workroom_id" => Portal.uuid_str(row.workroom_id),
        "severity" => "info",
        "occurred_at" => Portal.iso(row.inserted_at)
      }
    end)
  end

  defp pending_dream_conflicts([]), do: []

  defp pending_dream_conflicts(project_ids) do
    from(n in MemoryNote,
      where: n.project_id in ^project_ids and n.state == "proposed_conflict",
      order_by: [desc: n.updated_at],
      limit: 30,
      select: %{id: n.id, slug: n.slug, category: n.category, updated_at: n.updated_at}
    )
    |> Repo.all()
    |> Enum.map(fn row ->
      %{
        "id" => "dream:#{row.id}",
        "kind" => "proposed_conflict",
        "title" => "Dreaming conflict · #{row.slug}",
        "detail" => "Proposed update conflicts with human-verified #{row.category} note",
        "href" => "/portal/sessions?view=memory&note=#{URI.encode_www_form(row.id)}",
        "workroom_id" => nil,
        "severity" => "attention",
        "occurred_at" => Portal.iso(row.updated_at)
      }
    end)
  end

  defp format_thread_inbox(row) do
    %{
      "id" => "thread:#{row["id"]}",
      "kind" => row["kind"] || "thread_reply",
      "title" => "Thread activity · seq ##{row["event_seq"]}",
      "detail" => "Subscribed thread update",
      "href" => "/portal/workrooms/#{row["workroom_id"]}",
      "workroom_id" => row["workroom_id"],
      "severity" => "info",
      "occurred_at" => row["inserted_at"]
    }
  end

  defp filter_tasks(query, params) do
    query
    |> maybe_filter_project(params["project_id"])
    |> maybe_filter_state(params["state"])
    |> maybe_filter_mode(params["mode"])
    |> maybe_filter_search(params["q"])
  end

  defp maybe_filter_project(query, val) when is_binary(val) and val != "" do
    case Ecto.UUID.dump(val) do
      {:ok, bin} -> where(query, [t], t.project_id == ^bin)
      :error -> where(query, [t], false)
    end
  end

  defp maybe_filter_project(query, _), do: query
  defp maybe_filter_state(query, val) when val in @valid_task_states, do: where(query, [t], t.state == ^val)
  defp maybe_filter_state(query, _), do: query
  defp maybe_filter_mode(query, "co_working"), do: where(query, [t], t.execution_mode == "interactive")
  defp maybe_filter_mode(query, "gdd_auto"), do: where(query, [t], t.execution_mode == "gdd")
  defp maybe_filter_mode(query, "pr_review_auto"), do: where(query, [t], t.execution_mode == "trigger")
  defp maybe_filter_mode(query, _), do: query

  defp maybe_filter_search(query, val) when is_binary(val) do
    trimmed = String.trim(val)

    if trimmed == "" do
      query
    else
      pattern = "%#{String.replace(trimmed, ~r/[%_\\]/, "\\\\\\0")}%"
      where(query, [t], ilike(t.title, ^pattern))
    end
  end

  defp maybe_filter_search(query, _), do: query

  defp list_workrooms([]), do: []

  defp list_workrooms(project_bins) do
    from(w in "workrooms",
      left_join: t in "tasks",
      on: t.id == w.task_id,
      left_join: p in "projects",
      on: p.id == w.project_id,
      where: w.project_id in ^project_bins,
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
    |> Repo.all()
    |> Enum.map(fn w ->
      %{
        "id" => Portal.uuid_str(w.id),
        "task_id" => Portal.uuid_str(w.task_id),
        "reference" =>
          if(w.number,
            do: "#{String.upcase(w.project_slug || "SYM")}-#{w.number}",
            else: String.slice(Portal.uuid_str(w.id) || "", 0, 8)
          ),
        "title" => w.title || "Ad-hoc workroom",
        "harness" => harness_code(w.default_agent_profile),
        "execution_mode" => normalize_mode(w.execution_mode),
        "room_seq" => w.room_seq || 0,
        "state" => if((w.execution_mode || "interactive") == "interactive", do: "idle", else: "attention"),
        "updated_at" => Portal.iso(w.updated_at)
      }
    end)
  end

  defp resolve_team_project(team_id, project_id) when is_binary(project_id) and project_id != "" do
    case Ecto.UUID.dump(project_id) do
      {:ok, bin} ->
        case Repo.one(
               from p in "projects",
                 where: p.id == ^bin and p.team_id == type(^team_id, :binary_id),
                 select: %{id: p.id, slug: p.slug}
             ) do
          nil -> {:error, :project_not_found}
          p -> {:ok, %{bin: p.id, id: Portal.uuid_str(p.id), slug: p.slug}}
        end

      :error ->
        {:error, :project_not_found}
    end
  end

  defp resolve_team_project(team_id, _nil) do
    case Repo.one(
           from p in "projects",
             where: p.team_id == type(^team_id, :binary_id),
             order_by: [asc: p.inserted_at],
             limit: 1,
             select: %{id: p.id, slug: p.slug}
         ) do
      nil -> {:error, :project_not_found}
      p -> {:ok, %{bin: p.id, id: Portal.uuid_str(p.id), slug: p.slug}}
    end
  end

  defp normalize_mode("gdd"), do: "gdd_auto"
  defp normalize_mode("trigger"), do: "pr_review_auto"
  defp normalize_mode(_), do: "co_working"

  defp harness_code("claude_code"), do: "CC"
  defp harness_code("claude"), do: "CC"
  defp harness_code("omp"), do: "OMP"
  defp harness_code(_), do: "CX"
end
