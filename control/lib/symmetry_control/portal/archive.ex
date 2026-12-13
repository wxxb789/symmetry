defmodule SymmetryControl.Portal.Archive do
  @moduledoc """
  Portal projections for Session Explorer (browse + FTS with safe offset-spans,
  bounded turn-centered detail windows, independent cursors) and Team Dreaming
  Memory notes, on-demand revision history, citations, and CAS pinning.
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

  @valid_harnesses ~w(claude_code codex omp pi omo opencode dsh antigravity copilot)
  @valid_outcomes ~w(active succeeded failed aborted unknown)
  @browse_default_limit 40
  @browse_max_limit 100
  @search_default_limit 20
  @search_max_limit 50
  @turns_page_size 120
  @turns_half_window 60
  @notes_default_limit 50
  @notes_max_limit 100
  @notes_max_payload_bytes 512 * 1024
  @revisions_default_limit 20
  @revisions_max_limit 50
  @max_inline_proposals_per_note 5

  @spec list_sessions(Credential.t(), map()) :: {:ok, map()} | {:error, atom()}
  def list_sessions(credential, params \\ %{})

  def list_sessions(%Credential{kind: :user_session} = credential, params) when is_map(params) do
    with {:ok, team_id} <- Scope.team_id(credential),
         {:ok, filters} <- validate_session_filters(params) do
      team_bin = Ecto.UUID.dump!(team_id)
      query = filters.query

      projects = list_team_projects(team_bin)
      members = list_team_members(team_bin)

      if query == "" do
        with {:ok, {sessions, has_more, next_cursor}} <- browse_sessions(team_bin, filters) do
          {:ok,
           %{
             "mode" => "browse",
             "query" => "",
             "sessions" => sessions,
             "turn_hits" => [],
             "has_more" => has_more,
             "next_cursor" => next_cursor,
             "turns_has_more" => false,
             "turns_next_cursor" => nil,
             "projects" => projects,
             "members" => members
           }}
        end
      else
        project_ids = Scope.project_ids(team_id)
        scoped_ids = scoped_projects(project_ids, filters.project_id)

        if scoped_ids == [] do
          {:ok,
           %{
             "mode" => "search",
             "query" => query,
             "sessions" => [],
             "turn_hits" => [],
             "has_more" => false,
             "next_cursor" => nil,
             "turns_has_more" => false,
             "turns_next_cursor" => nil,
             "projects" => projects,
             "members" => members
           }}
        else
          base_search =
            %{
              "query" => query,
              "project_id" => filters.project_id,
              "harness" => filters.harness,
              "branch" => filters.branch,
              "outcome" => filters.outcome,
              "author" => filters.author,
              "limit" => filters.search_limit
            }
            |> Enum.reject(fn {_k, v} -> v in [nil, ""] end)
            |> Map.new()

          session_search_params =
            if is_integer(filters.session_offset) and filters.session_offset > 0,
              do: Map.put(base_search, "cursor", Integer.to_string(filters.session_offset)),
              else: base_search

          turn_search_params =
            if is_integer(filters.turn_offset) and filters.turn_offset > 0,
              do: Map.put(base_search, "cursor", Integer.to_string(filters.turn_offset)),
              else: base_search

          scope = %{team_id: team_id, project_ids: scoped_ids}

          # P2-08: Support explicit `scope=sessions | turns | both` so independent paging
          # executes ONLY the requested FTS query instead of running both every time.
          with {:ok, session_page} <- maybe_search_sessions(filters.search_scope, scope, session_search_params),
               {:ok, turn_page} <- maybe_search_turns(filters.search_scope, scope, turn_search_params) do
            next_session_cursor =
              if session_page.has_more,
                do: Integer.to_string(session_page.offset + length(session_page.rows))

            next_turn_cursor =
              if turn_page.has_more,
                do: Integer.to_string(turn_page.offset + length(turn_page.rows))

            {:ok,
             %{
               "mode" => "search",
               "query" => query,
               "sessions" => enrich_sessions(session_page.rows),
               "turn_hits" => Enum.map(turn_page.rows, &format_turn_hit/1),
               "has_more" => session_page.has_more,
               "next_cursor" => next_session_cursor,
               "turns_has_more" => turn_page.has_more,
               "turns_next_cursor" => next_turn_cursor,
               "projects" => projects,
               "members" => members
             }}
          end
        end
      end
    end
  end

  def list_sessions(_credential, _params), do: {:error, :forbidden}

  defp maybe_search_sessions(:turns, _scope, _params), do: {:ok, %{rows: [], has_more: false, offset: 0}}
  defp maybe_search_sessions(_scope_mode, scope, params), do: SearchBackend.impl().search_sessions(scope, params)

  defp maybe_search_turns(:sessions, _scope, _params), do: {:ok, %{rows: [], has_more: false, offset: 0}}
  defp maybe_search_turns(_scope_mode, scope, params), do: SearchBackend.impl().search_turns(scope, params)

  defp browse_sessions(team_bin, filters) do
    limit = filters.browse_limit
    offset = filters.session_offset

    base =
      from s in "collected_sessions",
        join: p in "projects",
        on: p.id == s.project_id,
        join: u in "users",
        on: u.id == s.user_id,
        where: p.team_id == ^team_bin and not s.is_quarantined,
        order_by: [desc: s.last_activity_at, desc: s.id],
        limit: ^(limit + 1),
        offset: ^offset,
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

    rows =
      base
      |> maybe_where_project(filters.project_id)
      |> maybe_where_eq(:harness_kind, filters.harness)
      |> maybe_where_eq(:git_branch, filters.branch)
      |> maybe_where_eq(:outcome, filters.outcome)
      |> maybe_where_uuid(:user_id, filters.author)
      |> Repo.all()

    {page_rows, has_more} =
      if length(rows) > limit,
        do: {Enum.take(rows, limit), true},
        else: {rows, false}

    next_cursor = if has_more, do: Integer.to_string(offset + length(page_rows))

    formatted =
      Enum.map(page_rows, fn row ->
        format_session_row(row, row.current_incarnation_seq || 1)
      end)

    {:ok, {formatted, has_more, next_cursor}}
  end

  @spec session_turns(Credential.t(), String.t(), map()) :: {:ok, map()} | {:error, atom()}
  def session_turns(credential, session_id, params \\ %{})

  def session_turns(%Credential{kind: :user_session} = credential, session_id, params) when is_map(params) do
    with {:ok, team_id} <- Scope.team_id(credential),
         {:ok, session_bin} <- Portal.dump_canonical_uuid(session_id),
         {:ok, requested_inc} <- Portal.parse_pg_pos_int(params["incarnation"], nil),
         {:ok, around_turn} <- Portal.parse_pg_pos_int(params["around_turn"], nil),
         {:ok, after_turn} <- Portal.parse_non_neg_int(params["after_turn"], nil),
         {:ok, before_turn} <- Portal.parse_pg_pos_int(params["before_turn"], nil) do
      team_bin = Ecto.UUID.dump!(team_id)

      session =
        Repo.one(
          from s in "collected_sessions",
            join: p in "projects",
            on: p.id == s.project_id,
            join: u in "users",
            on: u.id == s.user_id,
            where: s.id == ^session_bin and p.team_id == ^team_bin and not s.is_quarantined,
            select: %{
              id: s.id,
              title: s.title,
              native_session_id: s.native_session_id,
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
          incarnation = requested_inc || found.current_incarnation_seq || 1

          {rows, has_older, has_newer} =
            fetch_turn_window(session_bin, incarnation, around_turn, after_turn, before_turn)

          turns = Enum.map(rows, &format_turn_row(&1, session_id))

          {:ok,
           %{
             "session" => format_session_row(found, incarnation),
             "turns" => turns,
             "has_older" => has_older,
             "has_newer" => has_newer,
             "window_start_seq" => List.first(rows) && List.first(rows).turn_seq,
             "window_end_seq" => List.last(rows) && List.last(rows).turn_seq
           }}
      end
    else
      :error -> {:error, :not_found}
      {:error, reason} -> {:error, reason}
    end
  end

  def session_turns(_credential, _session_id, _params), do: {:error, :forbidden}

  defp fetch_turn_window(session_bin, incarnation, around_turn, after_turn, before_turn) do
    base =
      from t in "collected_turns",
        where: t.session_id == ^session_bin and t.incarnation_seq == ^incarnation,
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

    cond do
      is_integer(around_turn) ->
        # Bounded turn-centered window so citing turn 301 always mounts turn 301!
        start_seq = max(1, around_turn - @turns_half_window)

        rows =
          base
          |> where([t], t.turn_seq >= ^start_seq)
          |> order_by([t], asc: t.turn_seq)
          |> limit(^(@turns_page_size + 1))
          |> Repo.all()

        {page_rows, has_newer} =
          if length(rows) > @turns_page_size,
            do: {Enum.take(rows, @turns_page_size), true},
            else: {rows, false}

        first_seq = List.first(page_rows) && List.first(page_rows).turn_seq

        has_older =
          is_integer(first_seq) and first_seq > 1 and
            Repo.exists?(
              from t in "collected_turns",
                where:
                  t.session_id == ^session_bin and t.incarnation_seq == ^incarnation and
                    t.turn_seq < ^first_seq
            )

        {page_rows, has_older, has_newer}

      is_integer(before_turn) ->
        rows =
          base
          |> where([t], t.turn_seq < ^before_turn)
          |> order_by([t], desc: t.turn_seq)
          |> limit(^(@turns_page_size + 1))
          |> Repo.all()

        {page_desc, has_older} =
          if length(rows) > @turns_page_size,
            do: {Enum.take(rows, @turns_page_size), true},
            else: {rows, false}

        {Enum.reverse(page_desc), has_older, true}

      is_integer(after_turn) ->
        rows =
          base
          |> where([t], t.turn_seq > ^after_turn)
          |> order_by([t], asc: t.turn_seq)
          |> limit(^(@turns_page_size + 1))
          |> Repo.all()

        {page_rows, has_newer} =
          if length(rows) > @turns_page_size,
            do: {Enum.take(rows, @turns_page_size), true},
            else: {rows, false}

        {page_rows, after_turn > 0, has_newer}

      true ->
        rows =
          base
          |> order_by([t], asc: t.turn_seq)
          |> limit(^(@turns_page_size + 1))
          |> Repo.all()

        {page_rows, has_newer} =
          if length(rows) > @turns_page_size,
            do: {Enum.take(rows, @turns_page_size), true},
            else: {rows, false}

        {page_rows, false, has_newer}
    end
  end

  @spec list_memory_notes(Credential.t(), map()) :: {:ok, map()} | {:error, atom()}
  def list_memory_notes(credential, params \\ %{})

  def list_memory_notes(%Credential{kind: :user_session} = credential, params) when is_map(params) do
    with {:ok, team_id} <- Scope.team_id(credential),
         {:ok, offset} <- Portal.parse_non_neg_int(params["cursor"], 0),
         {:ok, limit} <- parse_bounded_limit(params["limit"], @notes_default_limit, @notes_max_limit),
         {:ok, project_bin} <- parse_optional_uuid_bin(params["project_id"]) do
      team_bin = Ecto.UUID.dump!(team_id)

      # Push team predicate directly into indexed project join instead of expanding project_ids.
      notes_query =
        from n in MemoryNote,
          join: p in "projects",
          on: p.id == type(n.project_id, :binary_id),
          where: p.team_id == ^team_bin and n.state in ["active", "proposed_conflict", "superseded"],
          order_by: [desc: n.updated_at, desc: n.id],
          limit: ^(limit + 1),
          offset: ^offset

      notes_query =
        if is_nil(project_bin),
          do: notes_query,
          else: where(notes_query, [n, p], p.id == ^project_bin)

      rows = Repo.all(notes_query)

      {notes, has_more} =
        if length(rows) > limit,
          do: {Enum.take(rows, limit), true},
          else: {rows, false}

      note_ids = Enum.map(notes, & &1.id)
      current_rev_ids = notes |> Enum.map(& &1.current_revision_id) |> Enum.reject(&is_nil/1)

      # P2-08: Load ONLY current + pending proposed revisions for the list payload
      # using SQL-bounded per-note windowing BEFORE materializing bodies, so one note
      # with many proposals never materializes unbounded rows in Elixir memory!
      current_revs_by_id =
        if current_rev_ids == [] do
          %{}
        else
          from(r in MemoryRevision,
            where: r.id in ^current_rev_ids and not r.is_quarantined
          )
          |> Repo.all()
          |> Map.new(&{&1.id, &1})
        end

      ranked_proposal_ids =
        if note_ids == [] do
          []
        else
          ranked_subquery =
            from(r in MemoryRevision,
              where: r.note_id in ^note_ids and not r.is_quarantined and r.disposition == "proposed",
              select: %{
                id: r.id,
                rn: over(row_number(), partition_by: r.note_id, order_by: [desc: r.revision])
              }
            )

          Repo.all(
            from(x in subquery(ranked_subquery), where: x.rn <= ^(@max_inline_proposals_per_note + 1), select: x.id)
          )
        end

      pending_revs_by_note =
        if ranked_proposal_ids == [] do
          %{}
        else
          from(r in MemoryRevision,
            where: r.id in ^ranked_proposal_ids,
            order_by: [desc: r.revision]
          )
          |> Repo.all()
          |> Enum.group_by(& &1.note_id)
        end

      rev_counts =
        if note_ids == [] do
          %{}
        else
          from(r in MemoryRevision,
            where: r.note_id in ^note_ids and not r.is_quarantined,
            group_by: r.note_id,
            select: {r.note_id, count(r.id)}
          )
          |> Repo.all()
          |> Map.new()
        end

      # P2-08: Inline the latest SQL-bounded proposals per note; older pending proposals
      # remain directly actionable via paginated revision history (`list_memory_note_revisions`).
      trimmed_by_note =
        Map.new(notes, fn note ->
          current = note.current_revision_id && Map.get(current_revs_by_id, note.current_revision_id)

          pending =
            note.id
            |> then(&Map.get(pending_revs_by_note, &1, []))
            |> Enum.reject(&(&1.id == note.current_revision_id))
            |> Enum.take(@max_inline_proposals_per_note)

          {note.id, {current, pending}}
        end)

      rev_ids =
        trimmed_by_note
        |> Enum.flat_map(fn {_id, {cur, pend}} ->
          if(cur, do: [cur.id], else: []) ++ Enum.map(pend, & &1.id)
        end)
        |> Enum.uniq()

      citations_by_rev =
        if rev_ids == [] do
          %{}
        else
          from(c in MemoryCitation, where: c.revision_id in ^rev_ids and not c.is_quarantined)
          |> Repo.all()
          |> Enum.group_by(& &1.revision_id)
        end

      # P2-08: Bound serialized note-list wire payload bytes and advance next_cursor
      # accurately if the byte cap is reached before `limit` notes.
      {formatted_rev, _used_bytes, truncated_by_bytes?} =
        Enum.reduce_while(notes, {[], 0, false}, fn note, {acc, used_bytes, _trunc} ->
          {current, pending} = Map.get(trimmed_by_note, note.id, {nil, []})

          entry = %{
            "note_id" => note.id,
            "project_id" => note.project_id,
            "slug" => note.slug,
            "category" => note.category,
            "state" => note.state,
            "lock_version" => note.lock_version,
            "pinned" => not is_nil(note.pinned_by_user_id),
            "pinned_by_user_id" => note.pinned_by_user_id,
            "superseded_by_note_id" => note.superseded_by_note_id,
            "updated_at" => Portal.iso(note.updated_at),
            "revision_count" => Map.get(rev_counts, note.id, 0),
            "current_revision" => current && format_revision(current, citations_by_rev),
            "pending_proposals" => Enum.map(pending, &format_revision_preview(&1, citations_by_rev)),
            "revisions" => []
          }

          entry_bytes = byte_size(Jason.encode!(entry))

          if acc != [] and used_bytes + entry_bytes > @notes_max_payload_bytes do
            {:halt, {acc, used_bytes, true}}
          else
            {:cont, {[entry | acc], used_bytes + entry_bytes, false}}
          end
        end)

      formatted = Enum.reverse(formatted_rev)
      effective_has_more = has_more or truncated_by_bytes?
      effective_cursor = if effective_has_more, do: Integer.to_string(offset + length(formatted))

      {:ok, %{"notes" => formatted, "has_more" => effective_has_more, "next_cursor" => effective_cursor}}
    end
  end

  def list_memory_notes(_credential, _params), do: {:error, :forbidden}

  @spec list_memory_note_revisions(Credential.t(), String.t(), map()) :: {:ok, map()} | {:error, atom()}
  def list_memory_note_revisions(credential, note_id, params \\ %{})

  def list_memory_note_revisions(%Credential{kind: :user_session} = credential, note_id, params) when is_map(params) do
    with {:ok, team_id} <- Scope.team_id(credential),
         {:ok, note_uuid} <- Portal.canonical_uuid(note_id),
         {:ok, offset} <- Portal.parse_non_neg_int(params["cursor"], 0),
         {:ok, limit} <- parse_bounded_limit(params["limit"], @revisions_default_limit, @revisions_max_limit) do
      team_bin = Ecto.UUID.dump!(team_id)

      exists? =
        Repo.exists?(
          from n in MemoryNote,
            join: p in "projects",
            on: p.id == type(n.project_id, :binary_id),
            where: n.id == ^note_uuid and p.team_id == ^team_bin
        )

      if exists? do
        rows =
          Repo.all(
            from(r in MemoryRevision,
              where: r.note_id == ^note_uuid and not r.is_quarantined,
              order_by: [desc: r.revision],
              limit: ^(limit + 1),
              offset: ^offset
            )
          )

        {revs, has_more} =
          if length(rows) > limit,
            do: {Enum.take(rows, limit), true},
            else: {rows, false}

        next_cursor = if has_more, do: Integer.to_string(offset + length(revs))
        rev_ids = Enum.map(revs, & &1.id)

        citations_by_rev =
          if rev_ids == [] do
            %{}
          else
            from(c in MemoryCitation, where: c.revision_id in ^rev_ids and not c.is_quarantined)
            |> Repo.all()
            |> Enum.group_by(& &1.revision_id)
          end

        {:ok,
         %{
           "note_id" => note_uuid,
           "revisions" => Enum.map(revs, &format_revision(&1, citations_by_rev)),
           "has_more" => has_more,
           "next_cursor" => next_cursor
         }}
      else
        {:error, :not_found}
      end
    else
      :error -> {:error, :not_found}
      {:error, reason} -> {:error, reason}
    end
  end

  def list_memory_note_revisions(_credential, _note_id, _params), do: {:error, :forbidden}

  @spec toggle_memory_pin(Credential.t(), String.t(), map()) :: {:ok, map()} | {:error, atom()}
  def toggle_memory_pin(%Credential{kind: :user_session, user_id: user_id} = credential, note_id, attrs)
      when is_map(attrs) do
    with {:ok, team_id} <- Scope.team_id(credential),
         {:ok, note_uuid} <- Portal.canonical_uuid(note_id),
         pinned when is_boolean(pinned) <- attrs["pinned"],
         {:ok, expected_version} <- parse_required_version(attrs["expected_lock_version"]) do
      team_bin = Ecto.UUID.dump!(team_id)
      next_pin = if pinned, do: user_id

      fn ->
        note =
          Repo.one(
            from n in MemoryNote,
              join: p in "projects",
              on: p.id == type(n.project_id, :binary_id),
              where: n.id == ^note_uuid and p.team_id == ^team_bin,
              lock: "FOR UPDATE"
          )

        cond do
          is_nil(note) ->
            Repo.rollback(:not_found)

          note.lock_version != expected_version ->
            Repo.rollback(:version_conflict)

          true ->
            next_version = note.lock_version + 1

            Repo.update_all(
              from(n in MemoryNote, where: n.id == ^note.id),
              set: [pinned_by_user_id: next_pin, lock_version: next_version, updated_at: Dreaming.now()]
            )

            %{
              "note_id" => note_uuid,
              "pinned" => pinned,
              "pinned_by_user_id" => next_pin,
              "lock_version" => next_version
            }
        end
      end
      |> Repo.transaction()
      |> case do
        {:ok, result} -> {:ok, result}
        {:error, reason} -> {:error, reason}
      end
    else
      :error -> {:error, :not_found}
      {:error, reason} -> {:error, reason}
      _ -> {:error, :invalid_request}
    end
  end

  def toggle_memory_pin(_credential, _note_id, _attrs), do: {:error, :forbidden}

  defp validate_session_filters(params) do
    with {:ok, query} <- parse_optional_string(params["query"], 512),
         {:ok, project_id} <- parse_optional_uuid_str(params["project_id"]),
         {:ok, author} <- parse_optional_uuid_str(params["author"]),
         {:ok, harness} <- parse_optional_enum(params["harness"], @valid_harnesses),
         {:ok, outcome} <- parse_optional_enum(params["outcome"], @valid_outcomes),
         {:ok, branch} <- parse_optional_string(params["branch"], 255),
         {:ok, session_offset} <- Portal.parse_non_neg_int(params["cursor"], 0),
         {:ok, turn_offset} <- Portal.parse_non_neg_int(params["turns_cursor"], 0),
         {:ok, search_scope} <- parse_search_scope(params["scope"]),
         {:ok, browse_limit} <- parse_bounded_limit(params["limit"], @browse_default_limit, @browse_max_limit),
         {:ok, search_limit} <- parse_bounded_limit(params["limit"], @search_default_limit, @search_max_limit) do
      {:ok,
       %{
         query: String.trim(query || ""),
         project_id: project_id,
         author: author,
         harness: harness,
         outcome: outcome,
         branch: if(branch && String.trim(branch) != "", do: String.trim(branch)),
         session_offset: session_offset,
         turn_offset: turn_offset,
         search_scope: search_scope,
         browse_limit: browse_limit,
         search_limit: search_limit
       }}
    end
  end

  defp parse_search_scope(nil), do: {:ok, :both}
  defp parse_search_scope(""), do: {:ok, :both}
  defp parse_search_scope("both"), do: {:ok, :both}
  defp parse_search_scope("sessions"), do: {:ok, :sessions}
  defp parse_search_scope("turns"), do: {:ok, :turns}
  defp parse_search_scope(_), do: {:error, :invalid_param}

  defp parse_optional_string(nil, _max), do: {:ok, nil}
  defp parse_optional_string("", _max), do: {:ok, nil}

  defp parse_optional_string(val, max) when is_binary(val) do
    if String.length(val) <= max, do: {:ok, val}, else: {:error, :invalid_param}
  end

  defp parse_optional_string(_, _max), do: {:error, :invalid_param}

  defp parse_optional_uuid_str(nil), do: {:ok, nil}
  defp parse_optional_uuid_str(""), do: {:ok, nil}

  defp parse_optional_uuid_str(val) do
    case Portal.canonical_uuid(val) do
      {:ok, uuid} -> {:ok, uuid}
      :error -> {:error, :invalid_param}
    end
  end

  defp parse_optional_uuid_bin(nil), do: {:ok, nil}
  defp parse_optional_uuid_bin(""), do: {:ok, nil}

  defp parse_optional_uuid_bin(val) do
    case Portal.dump_canonical_uuid(val) do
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

  defp parse_bounded_limit(nil, default, _max), do: {:ok, default}
  defp parse_bounded_limit("", default, _max), do: {:ok, default}

  defp parse_bounded_limit(val, _default, max) do
    with {:ok, n} <- Portal.parse_pg_pos_int(val, max) do
      {:ok, min(n, max)}
    end
  end

  # P2-07: Require explicit CAS `expected_lock_version` on portal pin mutations.
  defp parse_required_version(v) when is_integer(v) and v >= 0, do: {:ok, v}
  defp parse_required_version(_), do: {:error, :invalid_version}

  defp list_team_projects(team_bin) do
    from(p in "projects",
      where: p.team_id == ^team_bin,
      order_by: [asc: p.name],
      limit: 100,
      select: %{id: p.id, name: p.name, slug: p.slug}
    )
    |> Repo.all()
    |> Enum.map(&%{"id" => Portal.uuid_str(&1.id), "name" => &1.name, "slug" => &1.slug})
  end

  defp list_team_members(team_bin) do
    from(u in "users",
      where: u.team_id == ^team_bin and is_nil(u.disabled_at),
      order_by: [asc: u.display_name],
      limit: 200,
      select: %{id: u.id, display_name: u.display_name}
    )
    |> Repo.all()
    |> Enum.map(&%{"id" => Portal.uuid_str(&1.id), "display_name" => &1.display_name || "Member"})
  end

  defp scoped_projects(project_ids, project_id) when is_binary(project_id) and project_id != "" do
    if project_id in project_ids, do: [project_id], else: []
  end

  defp scoped_projects(project_ids, _), do: project_ids

  defp format_session_row(row, incarnation) do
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
      "incarnation_seq" => incarnation,
      "started_at" => Portal.iso(row.started_at),
      "last_activity_at" => Portal.iso(row.last_activity_at),
      "files_touched" => []
    }
  end

  defp format_turn_row(t, session_id) do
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
  end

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
        case Portal.dump_canonical_uuid(id) do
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

    session_bins =
      rows
      |> Enum.map(& &1["session_id"])
      |> Enum.reject(&is_nil/1)
      |> Enum.uniq()
      |> Enum.flat_map(fn id ->
        case Portal.dump_canonical_uuid(id) do
          {:ok, b} -> [b]
          _ -> []
        end
      end)

    meta_by_session =
      if session_bins == [] do
        %{}
      else
        from(s in "collected_sessions",
          join: p in "projects",
          on: p.id == s.project_id,
          where: s.id in ^session_bins,
          select: %{id: s.id, title: s.title, current_incarnation_seq: s.current_incarnation_seq, project_slug: p.slug}
        )
        |> Repo.all()
        |> Map.new(fn s -> {Portal.uuid_str(s.id), s} end)
      end

    Enum.map(rows, fn row ->
      meta = Map.get(meta_by_session, row["session_id"])

      row
      |> Map.put("title", (meta && meta.title) || row["title"] || row["native_session_id"])
      |> Map.put("project_slug", (meta && meta.project_slug) || row["project_slug"])
      |> Map.put("incarnation_seq", row["incarnation_seq"] || (meta && meta.current_incarnation_seq) || 1)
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

  # P2-08: Lightweight pending proposal preview in note list (bounded summary + empty body_markdown/citations
  # inline; full proposal body & citations load via paginated `/revisions`).
  defp format_revision_preview(rev, _citations_by_rev) do
    %{
      "revision_id" => rev.id,
      "revision" => rev.revision,
      "title" => rev.title,
      "summary_line" => rev.summary_line,
      "body_markdown" => "",
      "authored_by_kind" => rev.authored_by_kind,
      "human_verified" => rev.human_verified,
      "disposition" => rev.disposition,
      "inserted_at" => Portal.iso(rev.inserted_at),
      "citations" => []
    }
  end

  defp maybe_where_project(query, nil), do: query

  defp maybe_where_project(query, project_id) do
    {:ok, bin} = Portal.dump_canonical_uuid(project_id)
    where(query, [s], s.project_id == ^bin)
  end

  defp maybe_where_eq(query, _field, nil), do: query
  defp maybe_where_eq(query, field, val), do: where(query, [s], field(s, ^field) == ^val)

  defp maybe_where_uuid(query, _field, nil), do: query

  defp maybe_where_uuid(query, field, val) do
    {:ok, bin} = Portal.dump_canonical_uuid(val)
    where(query, [s], field(s, ^field) == ^bin)
  end
end
