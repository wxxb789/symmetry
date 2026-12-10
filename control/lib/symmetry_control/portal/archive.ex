defmodule SymmetryControl.Portal.Archive do
  @moduledoc """
  Portal projections for Session Explorer (browse + FTS with safe offset-spans)
  and Team Dreaming Memory notes, revision history, citations, and pinning.
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Archive.Dreaming
  alias SymmetryControl.Archive.MemoryCitation
  alias SymmetryControl.Archive.MemoryNote
  alias SymmetryControl.Archive.MemoryRevision
  alias SymmetryControl.Archive.Scope
  alias SymmetryControl.Archive.SearchBackend
  alias SymmetryControl.Portal
  alias SymmetryControl.Repo

  @spec list_sessions(Credential.t(), map()) :: {:ok, map()} | {:error, atom()}
  def list_sessions(credential, params \\ %{})

  def list_sessions(%Credential{kind: :user_session} = credential, params) do
    with {:ok, team_id} <- Scope.team_id(credential) do
      project_ids = Scope.project_ids(team_id)
      scoped_ids = scoped_projects(project_ids, params["project_id"])
      query = String.trim(to_string(params["query"] || ""))

      if query == "" do
        scoped_bins = Enum.map(scoped_ids, &Ecto.UUID.dump!/1)
        sessions = browse_sessions(scoped_bins, params)

        {:ok, %{"mode" => "browse", "query" => "", "sessions" => sessions, "turn_hits" => [], "has_more" => false}}
      else
        search_params =
          params
          |> Map.take(["project_id", "harness", "branch", "outcome", "author", "cursor", "limit"])
          |> Map.put("query", query)
          |> Enum.reject(fn {_k, v} -> v in [nil, ""] end)
          |> Map.new()

        scope = %{team_id: team_id, project_ids: scoped_ids}

        with {:ok, turn_page} <- SearchBackend.impl().search_turns(scope, search_params),
             {:ok, session_page} <- SearchBackend.impl().search_sessions(scope, search_params) do
          {:ok,
           %{
             "mode" => "search",
             "query" => query,
             "sessions" => enrich_sessions(session_page.rows),
             "turn_hits" => Enum.map(turn_page.rows, &format_turn_hit/1),
             "has_more" => session_page.has_more
           }}
        end
      end
    end
  end

  def list_sessions(_credential, _params), do: {:error, :forbidden}

  defp browse_sessions([], _params), do: []

  defp browse_sessions(scoped_bins, params) do
    base =
      from s in "collected_sessions",
        join: u in "users",
        on: u.id == s.user_id,
        join: p in "projects",
        on: p.id == s.project_id,
        where: s.project_id in ^scoped_bins and not s.is_quarantined,
        order_by: [desc: s.last_activity_at],
        limit: 100,
        select: %{
          id: s.id,
          native_session_id: s.native_session_id,
          title: s.title,
          harness_kind: s.harness_kind,
          harness_version: s.harness_version,
          origin: s.origin,
          origin_kind: s.origin_kind,
          git_branch: s.git_branch,
          head_oid: s.head_oid,
          outcome: s.outcome,
          project_id: s.project_id,
          project_slug: p.slug,
          user_id: s.user_id,
          member_name: u.display_name,
          turn_count: s.turn_count,
          current_incarnation_seq: s.current_incarnation_seq,
          started_at: s.started_at,
          last_activity_at: s.last_activity_at
        }

    base
    |> maybe_where_eq(:harness_kind, params["harness"])
    |> maybe_where_eq(:git_branch, params["branch"])
    |> maybe_where_eq(:outcome, params["outcome"])
    |> maybe_where_uuid(:user_id, params["author"])
    |> Repo.all()
    |> Enum.map(fn row ->
      %{
        "session_id" => Portal.uuid_str(row.id),
        "native_session_id" => row.native_session_id,
        "title" => row.title || row.native_session_id,
        "harness_kind" => row.harness_kind,
        "harness_version" => row.harness_version,
        "origin" => row.origin,
        "origin_kind" => row.origin_kind,
        "git_branch" => row.git_branch,
        "head_oid" => row.head_oid,
        "outcome" => row.outcome || "unknown",
        "project_id" => Portal.uuid_str(row.project_id),
        "project_slug" => row.project_slug,
        "user_id" => Portal.uuid_str(row.user_id),
        "member_name" => row.member_name || "Member",
        "turn_count" => row.turn_count,
        "incarnation_seq" => row.current_incarnation_seq || 1,
        "started_at" => Portal.iso(row.started_at),
        "last_activity_at" => Portal.iso(row.last_activity_at),
        "files_touched" => []
      }
    end)
  end

  @spec session_turns(Credential.t(), String.t(), map()) :: {:ok, map()} | {:error, atom()}
  def session_turns(credential, session_id, params \\ %{})

  def session_turns(%Credential{kind: :user_session} = credential, session_id, params) do
    with {:ok, team_id} <- Scope.team_id(credential),
         {:ok, session_bin} <- Ecto.UUID.dump(session_id) do
      project_bins = team_id |> Scope.project_ids() |> Enum.map(&Ecto.UUID.dump!/1)

      session =
        Repo.one(
          from s in "collected_sessions",
            join: u in "users",
            on: u.id == s.user_id,
            join: p in "projects",
            on: p.id == s.project_id,
            where: s.id == ^session_bin and s.project_id in ^project_bins and not s.is_quarantined,
            select: %{
              id: s.id,
              title: s.title,
              native_session_id: s.native_session_id,
              harness_kind: s.harness_kind,
              git_branch: s.git_branch,
              head_oid: s.head_oid,
              outcome: s.outcome,
              project_id: s.project_id,
              project_slug: p.slug,
              member_name: u.display_name,
              current_incarnation_seq: s.current_incarnation_seq,
              turn_count: s.turn_count,
              started_at: s.started_at,
              last_activity_at: s.last_activity_at
            }
        )

      case session do
        nil ->
          {:error, :not_found}

        found ->
          incarnation = parse_pos_int(params["incarnation"], found.current_incarnation_seq || 1)

          turns =
            from(t in "collected_turns",
              where: t.session_id == ^session_bin and t.incarnation_seq == ^incarnation,
              order_by: [asc: t.turn_seq],
              limit: 300,
              select: %{
                id: t.id,
                incarnation_seq: t.incarnation_seq,
                turn_seq: t.turn_seq,
                role: t.role,
                model: t.model,
                tool_name: t.tool_name,
                files_touched: t.files_touched,
                content_text: t.content_text,
                is_quarantined: t.is_quarantined,
                is_imported_seed: t.is_imported_seed,
                occurred_at: t.occurred_at
              }
            )
            |> Repo.all()
            |> Enum.map(fn t ->
              %{
                "turn_id" => Portal.uuid_str(t.id),
                "session_id" => session_id,
                "incarnation_seq" => t.incarnation_seq,
                "turn_seq" => t.turn_seq,
                "role" => t.role,
                "model" => t.model,
                "tool_name" => if(t.is_quarantined, do: nil, else: t.tool_name),
                "files_touched" => if(t.is_quarantined, do: [], else: t.files_touched || []),
                "content_text" => if(t.is_quarantined, do: "", else: t.content_text || ""),
                "is_quarantined" => t.is_quarantined,
                "is_imported_seed" => t.is_imported_seed,
                "occurred_at" => Portal.iso(t.occurred_at)
              }
            end)

          {:ok,
           %{
             "session" => %{
               "session_id" => Portal.uuid_str(found.id),
               "title" => found.title || found.native_session_id,
               "native_session_id" => found.native_session_id,
               "harness_kind" => found.harness_kind,
               "git_branch" => found.git_branch,
               "head_oid" => found.head_oid,
               "outcome" => found.outcome || "unknown",
               "project_id" => Portal.uuid_str(found.project_id),
               "project_slug" => found.project_slug,
               "member_name" => found.member_name || "Member",
               "incarnation_seq" => incarnation,
               "turn_count" => found.turn_count,
               "started_at" => Portal.iso(found.started_at),
               "last_activity_at" => Portal.iso(found.last_activity_at)
             },
             "turns" => turns
           }}
      end
    else
      :error -> {:error, :not_found}
      {:error, reason} -> {:error, reason}
    end
  end

  def session_turns(_credential, _session_id, _params), do: {:error, :forbidden}

  @spec list_memory_notes(Credential.t()) :: {:ok, map()} | {:error, :forbidden}
  def list_memory_notes(%Credential{kind: :user_session} = credential) do
    with {:ok, team_id} <- Scope.team_id(credential) do
      project_ids = Scope.project_ids(team_id)

      notes =
        Repo.all(
          from n in MemoryNote,
            where: n.project_id in ^project_ids and n.state in ["active", "proposed_conflict", "superseded"],
            order_by: [desc: n.updated_at],
            limit: 100
        )

      note_ids = Enum.map(notes, & &1.id)

      revisions_by_note =
        if note_ids == [] do
          %{}
        else
          from(r in MemoryRevision,
            where: r.note_id in ^note_ids and not r.is_quarantined,
            order_by: [desc: r.revision]
          )
          |> Repo.all()
          |> Enum.group_by(& &1.note_id)
        end

      rev_ids = revisions_by_note |> Map.values() |> List.flatten() |> Enum.map(& &1.id)

      citations_by_rev =
        if rev_ids == [] do
          %{}
        else
          from(c in MemoryCitation, where: c.revision_id in ^rev_ids and not c.is_quarantined)
          |> Repo.all()
          |> Enum.group_by(& &1.revision_id)
        end

      formatted =
        Enum.map(notes, fn note ->
          revs = Map.get(revisions_by_note, note.id, [])
          current = Enum.find(revs, &(&1.id == note.current_revision_id)) || List.first(revs)
          pending = Enum.filter(revs, &(&1.disposition == "proposed" and &1.id != note.current_revision_id))

          %{
            "note_id" => note.id,
            "project_id" => note.project_id,
            "slug" => note.slug,
            "category" => note.category,
            "state" => note.state,
            "pinned" => not is_nil(note.pinned_by_user_id),
            "pinned_by_user_id" => note.pinned_by_user_id,
            "superseded_by_note_id" => note.superseded_by_note_id,
            "updated_at" => Portal.iso(note.updated_at),
            "current_revision" => current && format_revision(current, citations_by_rev),
            "pending_proposals" => Enum.map(pending, &format_revision(&1, citations_by_rev)),
            "revisions" => Enum.map(revs, &format_revision(&1, citations_by_rev))
          }
        end)

      {:ok, %{"notes" => formatted}}
    end
  end

  def list_memory_notes(_credential), do: {:error, :forbidden}

  @spec toggle_memory_pin(Credential.t(), String.t(), boolean()) :: {:ok, map()} | {:error, atom()}
  def toggle_memory_pin(%Credential{kind: :user_session, user_id: user_id} = credential, note_id, pinned) do
    with {:ok, team_id} <- Scope.team_id(credential),
         {:ok, note_uuid} <- Ecto.UUID.cast(note_id) do
      project_ids = Scope.project_ids(team_id)
      next_pin = if pinned, do: user_id

      case Repo.update_all(
             from(n in MemoryNote, where: n.id == ^note_uuid and n.project_id in ^project_ids),
             set: [pinned_by_user_id: next_pin, updated_at: Dreaming.now()]
           ) do
        {1, _} -> {:ok, %{"note_id" => note_uuid, "pinned" => pinned, "pinned_by_user_id" => next_pin}}
        _ -> {:error, :not_found}
      end
    else
      :error -> {:error, :not_found}
      {:error, reason} -> {:error, reason}
    end
  end

  def toggle_memory_pin(_credential, _note_id, _pinned), do: {:error, :forbidden}

  defp scoped_projects(project_ids, project_id) when is_binary(project_id) and project_id != "" do
    if project_id in project_ids, do: [project_id], else: []
  end

  defp scoped_projects(project_ids, _), do: project_ids

  defp format_turn_hit(hit) do
    snippet =
      case hit["snippet"] do
        %{"text" => text, "match_spans" => spans} ->
          %{"text" => text, "match_spans" => spans}

        text when is_binary(text) ->
          %{"text" => text, "match_spans" => hit["spans"] || []}

        _ ->
          %{"text" => "", "match_spans" => []}
      end

    hit
    |> Map.delete("spans")
    |> Map.put("snippet", snippet)
  end

  defp enrich_sessions(rows) do
    user_bins =
      rows
      |> Enum.map(& &1["user_id"])
      |> Enum.reject(&is_nil/1)
      |> Enum.uniq()
      |> Enum.flat_map(fn id ->
        case Ecto.UUID.dump(id) do
          {:ok, b} -> [b]
          _ -> []
        end
      end)

    users =
      if user_bins == [] do
        %{}
      else
        from(u in "users", where: u.id in ^user_bins, select: %{id: u.id, display_name: u.display_name})
        |> Repo.all()
        |> Map.new(fn u -> {Portal.uuid_str(u.id), u.display_name || "Member"} end)
      end

    Enum.map(rows, fn row ->
      row
      |> Map.put_new("title", row["native_session_id"])
      |> Map.put_new("incarnation_seq", 1)
      |> Map.put("member_name", Map.get(users, row["user_id"], "Member"))
    end)
  end

  defp format_revision(rev, citations_by_rev) do
    cites =
      citations_by_rev
      |> Map.get(rev.id, [])
      |> Enum.map(fn c ->
        %{
          "turn_id" => c.turn_id,
          "session_id" => c.session_id,
          "incarnation_seq" => c.incarnation_seq,
          "turn_seq" => c.turn_seq,
          "excerpt" => c.excerpt
        }
      end)

    %{
      "revision_id" => rev.id,
      "revision" => rev.revision,
      "title" => rev.title,
      "summary_line" => rev.summary_line,
      "body_markdown" => rev.body_markdown,
      "authored_by_kind" => rev.authored_by_kind,
      "human_verified" => rev.human_verified,
      "disposition" => rev.disposition,
      "inserted_at" => Portal.iso(rev.inserted_at),
      "citations" => cites
    }
  end

  defp maybe_where_eq(query, _field, val) when val in [nil, ""], do: query
  defp maybe_where_eq(query, field, val), do: where(query, [s], field(s, ^field) == ^val)

  defp maybe_where_uuid(query, _field, val) when val in [nil, ""], do: query

  defp maybe_where_uuid(query, field, val) do
    case Ecto.UUID.dump(val) do
      {:ok, bin} -> where(query, [s], field(s, ^field) == ^bin)
      :error -> where(query, [s], false)
    end
  end

  defp parse_pos_int(val, default) when is_binary(val) do
    case Integer.parse(val) do
      {n, ""} when n > 0 -> n
      _ -> default
    end
  end

  defp parse_pos_int(_, default), do: default
end
