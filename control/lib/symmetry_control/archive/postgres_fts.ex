defmodule SymmetryControl.Archive.PostgresFts do
  @moduledoc """
  PostgreSQL 18 native FTS over the immutable `collected_turns.search_tsv`
  generated column plus structured archive filters.

  Every query runs with `SET LOCAL statement_timeout = '1500ms'`, always filters
  `NOT is_quarantined AND NOT is_imported_seed`, and returns plain-text excerpts
  with character offset spans derived from the text itself. No `ts_headline`
  HTML is ever produced.
  """

  @behaviour SymmetryControl.Archive.SearchBackend

  alias SymmetryControl.Archive.Bounds
  alias SymmetryControl.Archive.ScanGrammar
  alias SymmetryControl.Archive.Scope
  alias SymmetryControl.Archive.SnippetSpans
  alias SymmetryControl.Archive.UUID
  alias SymmetryControl.Repo

  @snippet_bytes 240
  @outline_preview 120
  @max_pg_int 2_147_483_647
  @default_scan_budget_ms 1_500

  @impl true
  def search_turns(scope, params) do
    limit = clamp_limit(params["limit"], 20)

    with {:ok, offset} <- parse_offset(params["cursor"]) do
      {where, values} = turn_filters(scope, params, 3)

      # Fetch limit + 1 to detect whether additional rows exist beyond this page.
      # Strip/substitute any literal sentinel bytes (\x1E / \x1F) from source
      # text before calling `ts_headline` with per-call unique sentinels so
      # source text can NEVER spoof highlight spans.
      token = Integer.to_string(System.unique_integer([:positive]))
      start_sel = <<0x1E>> <> "S" <> token <> <<0x1E>>
      stop_sel = <<0x1F>> <> "E" <> token <> <<0x1F>>

      headline_opts =
        "StartSel=#{start_sel}, StopSel=#{stop_sel}, MaxWords=40, MinWords=10, MaxFragments=1, HighlightAll=false"

      sql = """
      SELECT t.id::text, t.session_id::text, t.incarnation_seq, t.turn_seq, t.role,
             t.occurred_at, t.files_touched, t.tool_name, t.content_text,
             s.harness_kind, s.project_id::text, s.user_id::text,
             ts_rank_cd(t.search_tsv, q.tsq) AS rank,
             ts_headline(
               'english',
               translate(coalesce(t.content_text, ''), E'\\x1E\\x1F', '  '),
               q.tsq,
               '#{headline_opts}'
             ) AS content_headline
      FROM collected_turns t
      JOIN collected_sessions s ON s.id = t.session_id
      CROSS JOIN LATERAL (
        SELECT websearch_to_tsquery('english', $1) || websearch_to_tsquery('simple', $1) AS tsq
      ) q
      WHERE t.search_tsv @@ q.tsq
        AND NOT t.is_quarantined AND NOT t.is_imported_seed AND NOT s.is_quarantined
        AND s.project_id = ANY($2::uuid[])
        #{where}
      ORDER BY rank DESC, t.occurred_at DESC, t.id
      LIMIT #{limit + 1} OFFSET #{offset}
      """

      with {:ok, rows} <- timed_query_result(sql, [params["query"], UUID.dump_all(scope.project_ids) | values]) do
        {page_rows, has_more} = split_page(rows, limit)

        {:ok,
         %{
           rows: Enum.map(page_rows, &turn_hit(&1, params["query"], {start_sel, stop_sel})),
           has_more: has_more,
           offset: offset
         }}
      end
    end
  end

  @impl true
  def search_sessions(scope, params) do
    limit = clamp_limit(params["limit"], 20)

    with {:ok, offset} <- parse_offset(params["cursor"]) do
      {where, values} = turn_filters(scope, params, 3)

      # Aggregate distinct scalar paths via a lateral subquery so pathless hits
      # (files_touched = '{}') and uneven array lengths never crash array_agg(text[]).
      sql = """
      SELECT s.id::text, s.native_session_id, s.harness_kind, s.harness_version, s.origin,
             s.origin_kind, s.git_branch, s.head_oid, s.outcome, s.project_id::text,
             s.user_id::text, s.turn_count, s.current_incarnation_seq, s.started_at, s.last_activity_at, s.is_quarantined,
             max(ts_rank_cd(t.search_tsv, q.tsq)) AS rank,
             count(*) AS matching_turns,
             COALESCE(
               (
                 SELECT array_agg(f ORDER BY f)
                 FROM (
                   SELECT DISTINCT unnest(t2.files_touched) AS f
                   FROM collected_turns t2
                   WHERE t2.session_id = s.id
                     AND NOT t2.is_quarantined
                     AND NOT t2.is_imported_seed
                   LIMIT 30
                 ) pf
               ),
               '{}'::text[]
             ) AS files
      FROM collected_turns t
      JOIN collected_sessions s ON s.id = t.session_id
      CROSS JOIN LATERAL (
        SELECT websearch_to_tsquery('english', $1) || websearch_to_tsquery('simple', $1) AS tsq
      ) q
      WHERE t.search_tsv @@ q.tsq
        AND NOT t.is_quarantined AND NOT t.is_imported_seed AND NOT s.is_quarantined
        AND s.project_id = ANY($2::uuid[])
        #{where}
      GROUP BY s.id
      ORDER BY rank DESC, s.last_activity_at DESC, s.id
      LIMIT #{limit + 1} OFFSET #{offset}
      """

      with {:ok, rows} <- timed_query_result(sql, [params["query"], UUID.dump_all(scope.project_ids) | values]) do
        {page_rows, has_more} = split_page(rows, limit)

        mapped =
          Enum.map(page_rows, fn row ->
            %{
              "session_id" => row["id"],
              "native_session_id" => row["native_session_id"],
              "harness_kind" => row["harness_kind"],
              "harness_version" => row["harness_version"],
              "origin" => row["origin"],
              "origin_kind" => row["origin_kind"],
              "git_branch" => row["git_branch"],
              "head_oid" => row["head_oid"],
              "outcome" => row["outcome"],
              "project_id" => row["project_id"],
              "user_id" => row["user_id"],
              "turn_count" => row["turn_count"],
              "incarnation_seq" => row["current_incarnation_seq"] || 1,
              "started_at" => iso(row["started_at"]),
              "last_activity_at" => iso(row["last_activity_at"]),
              "matching_turns" => row["matching_turns"],
              "files_touched" => Enum.take(row["files"] || [], 30)
            }
          end)

        {:ok, %{rows: mapped, has_more: has_more, offset: offset}}
      end
    end
  end

  @impl true
  def search_memories(scope, params) do
    limit = clamp_limit(params["limit"], 20)

    with {:ok, offset} <- parse_offset(params["cursor"]) do
      {where, values} = memory_filters(scope, params, 3)

      sql = """
      SELECT note_id, slug, category, state, project_id, revision_id, revision,
             title, summary_line, body_markdown, human_verified, disposition, inserted_at, rank
      FROM (
        SELECT DISTINCT ON (n.id)
               n.id::text AS note_id, n.slug, n.category, n.state, n.project_id::text,
               r.id::text AS revision_id, r.revision, r.title, r.summary_line, r.body_markdown,
               r.human_verified, r.disposition, r.inserted_at,
               ts_rank_cd(to_tsvector('english', coalesce(r.title, '') || ' ' || coalesce(r.summary_line, '') || ' ' || coalesce(r.body_markdown, '')), q.tsq) AS rank
        FROM memory_notes n
        JOIN memory_revisions r ON r.note_id = n.id
        CROSS JOIN LATERAL (
          SELECT websearch_to_tsquery('english', $1) || websearch_to_tsquery('simple', $1) AS tsq
        ) q
        WHERE NOT r.is_quarantined
          AND r.disposition IN ('proposed', 'approved')
          AND n.state IN ('active', 'proposed_conflict')
          AND (
            r.id = n.current_revision_id
            OR (n.state = 'proposed_conflict' AND r.disposition = 'proposed')
          )
          AND n.project_id = ANY($2::uuid[])
          #{where}
          AND to_tsvector('english', coalesce(r.title, '') || ' ' || coalesce(r.summary_line, '') || ' ' || coalesce(r.body_markdown, '')) @@ q.tsq
        ORDER BY n.id, r.revision DESC
      ) ranked
      ORDER BY rank DESC, inserted_at DESC, note_id
      LIMIT #{limit + 1} OFFSET #{offset}
      """

      rows = timed_query(sql, [params["query"], UUID.dump_all(scope.project_ids) | values])
      {page_rows, has_more} = split_page(rows, limit)

      mapped =
        Enum.map(page_rows, fn row ->
          %{
            "note_id" => row["note_id"],
            "revision_id" => row["revision_id"],
            "slug" => row["slug"],
            "category" => row["category"],
            "state" => row["state"],
            "disposition" => row["disposition"],
            "project_id" => row["project_id"],
            "title" => row["title"],
            "summary_line" => row["summary_line"],
            "body_markdown" => Bounds.trim_utf8(row["body_markdown"] || "", 512),
            "human_verified" => row["human_verified"],
            "snippet" => snippet(row["body_markdown"] || "", params["query"], @snippet_bytes)
          }
        end)

      {:ok, %{rows: mapped, has_more: has_more, offset: offset}}
    end
  end

  @impl true
  def get_turn(scope, params) do
    limit = min(max(params["limit"] || 5, 1), 5)

    case turn_identity(params, 2) do
      {:error, :invalid} ->
        {:error, :invalid}

      {:ok, {where, values}} ->
        sql = """
        SELECT t.id::text, t.session_id::text, t.incarnation_seq, t.turn_seq, t.role,
               t.native_entry_id, t.parent_entry_id, t.model, t.tool_name, t.files_touched,
               t.content_text, t.structured_payload, t.content_truncated, t.omitted_bytes,
               t.occurred_at, t.is_quarantined, t.is_imported_seed,
               t.payload_expired_at, s.project_id::text, s.harness_kind, s.native_session_id
        FROM collected_turns t
        JOIN collected_sessions s ON s.id = t.session_id
        WHERE s.project_id = ANY($1::uuid[])
          #{where}
        ORDER BY t.incarnation_seq, t.turn_seq
        LIMIT #{limit}
        """

        rows = timed_query(sql, [UUID.dump_all(scope.project_ids) | values])

        case rows do
          [] ->
            {:error, :not_found}

          rows ->
            if Enum.any?(rows, & &1["is_quarantined"]) do
              {:error, :quarantined}
            else
              {:ok,
               Enum.map(rows, fn row ->
                 content = row["content_text"] || ""

                 %{
                   "turn_id" => row["id"],
                   "session_id" => row["session_id"],
                   "incarnation_seq" => row["incarnation_seq"],
                   "turn_seq" => row["turn_seq"],
                   "role" => row["role"],
                   "harness_kind" => row["harness_kind"],
                   "native_entry_id" => row["native_entry_id"],
                   "parent_entry_id" => row["parent_entry_id"],
                   "model" => row["model"],
                   "tool_name" => row["tool_name"],
                   "files_touched" => row["files_touched"] || [],
                   "content_text" => content,
                   "structured_payload" => row["structured_payload"],
                   "occurred_at" => iso(row["occurred_at"]),
                   "is_imported_seed" => row["is_imported_seed"],
                   "payload_expired_at" => iso(row["payload_expired_at"]),
                   "truncated" => row["content_truncated"] == true,
                   "total_bytes" => byte_size(content) + (row["omitted_bytes"] || 0),
                   "portal_path" =>
                     "/portal/archive/#{row["session_id"]}?incarnation=#{row["incarnation_seq"]}#turn-#{row["turn_seq"]}"
                 }
               end)}
            end
        end
    end
  end

  @impl true
  def scan_turns(scope, params) do
    session_id = params["session_id"] || params["session"]

    with {:ok, session_uuid} <- cast_uuid(session_id),
         {:ok, {cursor_mode, cursor_val}} <- parse_scan_cursor(params["cursor"]),
         {:ok, fun} <- linear_matcher(params["keyword_or_re2"]) do
      case timed_scoped_session(scope, session_uuid) do
        nil ->
          {:error, :not_found}

        session ->
          incarnation = params["incarnation_seq"] || session["current_incarnation_seq"]
          base_from_seq = params["from_seq"] || 1
          to_seq = params["to_seq"] || 2_147_483_647
          limit = clamp_limit(params["limit"], 20)
          role_filter = normalize_role_filter(params["role_filter"])

          {from_seq, offset} =
            case cursor_mode do
              :seq -> {max(base_from_seq, cursor_val), 0}
              :offset -> {base_from_seq, cursor_val}
            end

          {role_clause, role_vals} =
            if role_filter == [] do
              {"", []}
            else
              {"AND t.role = ANY($5::text[])", [role_filter]}
            end

          sql = """
          SELECT t.id::text, t.session_id::text, t.incarnation_seq, t.turn_seq, t.role,
                 t.tool_name, t.content_text
          FROM collected_turns t
          WHERE t.session_id = $1::uuid
            AND t.incarnation_seq = $2
            AND t.turn_seq >= $3
            AND t.turn_seq <= $4
            AND NOT t.is_quarantined
            AND NOT t.is_imported_seed
            #{role_clause}
          ORDER BY t.turn_seq ASC
          LIMIT 501
          """

          raw_rows = timed_query(sql, [session_uuid, incarnation, from_seq, to_seq | role_vals])
          {rows, batch_has_more} = split_page(raw_rows, 500)
          clock = scan_clock()
          deadline = clock.() + scan_budget_ms()

          {matched_all, resume_seq} = filter_with_budget(rows, fun, deadline, clock)
          unconsumed_offset? = cursor_mode == :offset and offset > 0 and length(matched_all) < offset
          matched = Enum.drop(matched_all, offset)
          {page_rows, matched_has_more} = split_page(matched, limit)

          batch_next_seq =
            if batch_has_more and rows != [] do
              List.last(rows)["turn_seq"] + 1
            end

          first_seq =
            case rows do
              [first | _] -> first["turn_seq"]
              [] -> nil
            end

          hits =
            Enum.map(page_rows, fn row ->
              %{
                "turn_id" => row["id"],
                "session_id" => row["session_id"],
                "incarnation_seq" => row["incarnation_seq"],
                "turn_seq" => row["turn_seq"],
                "role" => row["role"],
                "preview" => Bounds.trim_utf8(row["content_text"] || "", 160)
              }
            end)

          next_seq =
            cond do
              matched_has_more -> List.last(page_rows)["turn_seq"] + 1
              is_integer(resume_seq) -> resume_seq
              is_integer(batch_next_seq) -> batch_next_seq
              true -> nil
            end

          cond do
            unconsumed_offset? and is_integer(next_seq) ->
              {:error, :scan_timeout}

            hits == [] and is_integer(resume_seq) and is_integer(first_seq) and resume_seq <= first_seq ->
              {:error, :scan_timeout}

            hits == [] and is_integer(resume_seq) and cursor_mode == :seq and resume_seq <= cursor_val ->
              {:error, :scan_timeout}

            true ->
              {:ok,
               %{
                 rows: hits,
                 has_more: matched_has_more or is_integer(next_seq),
                 offset: offset,
                 next_seq: next_seq
               }}
          end
      end
    else
      {:error, :invalid_cursor} -> {:error, :invalid_cursor}
      _ -> {:error, :invalid}
    end
  end

  @impl true
  def sketch(scope, params) do
    session_id = params["session_id"] || params["session"]

    with {:ok, session_uuid} <- cast_uuid(session_id),
         {:ok, offset} <- parse_offset(params["cursor"]) do
      case timed_scoped_session(scope, session_uuid) do
        nil ->
          {:error, :not_found}

        session ->
          incarnation = params["incarnation_seq"] || session["current_incarnation_seq"]

          sql = """
          SELECT t.id::text, t.turn_seq, t.role, t.files_touched, t.content_text
          FROM collected_turns t
          WHERE t.session_id = $1::uuid
            AND t.incarnation_seq = $2
            AND NOT t.is_quarantined
          ORDER BY t.turn_seq ASC
          LIMIT 61 OFFSET $3
          """

          rows = timed_query(sql, [session_uuid, incarnation, offset])
          {page_rows, has_more} = split_page(rows, 60)

          files =
            page_rows
            |> Enum.flat_map(&(&1["files_touched"] || []))
            |> Enum.uniq()
            |> Enum.take(30)

          {:ok,
           %{
             sketch: %{
               "session_id" => session["id"],
               "native_session_id" => session["native_session_id"],
               "harness_kind" => session["harness_kind"],
               "origin" => session["origin"],
               "outcome" => session["outcome"],
               "git_branch" => session["git_branch"],
               "incarnation_seq" => incarnation,
               "current_incarnation_seq" => session["current_incarnation_seq"],
               "turn_count" => session["turn_count"],
               "started_at" => iso(session["started_at"]),
               "last_activity_at" => iso(session["last_activity_at"]),
               "files_touched" => files,
               "outline" =>
                 Enum.map(page_rows, fn row ->
                   %{
                     "turn_id" => row["id"],
                     "turn_seq" => row["turn_seq"],
                     "role" => row["role"],
                     "preview" => Bounds.trim_utf8(row["content_text"] || "", @outline_preview)
                   }
                 end)
             },
             has_more: has_more,
             offset: offset
           }}
      end
    else
      {:error, :invalid_cursor} ->
        {:error, :invalid_cursor}

      _ ->
        {:error, :not_found}
    end
  end

  @impl true
  def room_turns(scope, params) do
    workroom_id = params["workroom_id"]
    from_seq = params["from_seq"]
    to_seq = params["to_seq"]
    limit = clamp_limit(params["limit"], 20)

    with {:ok, workroom_uuid} <- cast_uuid(workroom_id),
         true <- is_integer(from_seq) and is_integer(to_seq) and to_seq >= from_seq,
         {:ok, offset} <- parse_offset(params["cursor"]) do
      owns_sql = """
      SELECT w.id::text
      FROM workrooms w
      JOIN projects p ON p.id = w.project_id
      WHERE w.id = $1::uuid
        AND p.team_id = $2::uuid
        AND w.project_id = ANY($3::uuid[])
      LIMIT 1
      """

      case timed_query(owns_sql, [
             workroom_uuid,
             SymmetryControl.UUID.dump(scope.team_id),
             UUID.dump_all(scope.project_ids)
           ]) do
        [] ->
          {:error, :not_found}

        [_] ->
          events_sql = """
          SELECT e.seq, e.id::text, e.kind, e.author_kind, e.author_user_id::text, e.payload,
                 e.occurred_at, e.archive_turn_id::text, e.archive_session_id::text,
                 e.archive_incarnation_seq, e.archive_turn_seq
          FROM room_events e
          LEFT JOIN collected_turns t ON t.id = e.archive_turn_id
          WHERE e.workroom_id = $1::uuid
            AND e.seq >= $2
            AND e.seq <= $3
            AND NOT e.is_quarantined
            AND (e.archive_turn_id IS NULL OR NOT t.is_quarantined)
          ORDER BY e.seq ASC
          LIMIT #{limit + 1} OFFSET #{offset}
          """

          rows = timed_query(events_sql, [workroom_uuid, from_seq, to_seq])
          {page_rows, has_more} = split_page(rows, limit)

          mapped =
            Enum.map(page_rows, fn row ->
              %{
                "seq" => row["seq"],
                "event_id" => row["id"],
                "kind" => row["kind"],
                "author_kind" => row["author_kind"],
                "author_user_id" => row["author_user_id"],
                "payload" => row["payload"],
                "occurred_at" => iso(row["occurred_at"]),
                "archive_turn_id" => row["archive_turn_id"],
                "archive_session_id" => row["archive_session_id"],
                "archive_incarnation_seq" => row["archive_incarnation_seq"],
                "archive_turn_seq" => row["archive_turn_seq"]
              }
            end)

          {:ok, %{rows: mapped, has_more: has_more, offset: offset}}
      end
    else
      _ -> {:error, :invalid}
    end
  end

  # --- filters -----------------------------------------------------------

  defp turn_filters(scope, params, start_index) do
    {clauses, values, next} =
      {[], [], start_index}
      |> add_uuid_filter(params["project_id"], "s.project_id = $IDX::uuid")
      |> add_uuid_filter(params["author"], "s.user_id = $IDX::uuid")
      |> add_filter(params["harness"], "s.harness_kind = $IDX")
      |> add_filter(params["branch"], "s.git_branch = $IDX")
      |> add_filter(params["outcome"], "s.outcome = $IDX")
      |> add_since(params["since"])

    {clauses, values, next} =
      case params["file_path"] do
        path when is_binary(path) and path != "" ->
          {clauses ++ ["AND t.files_touched @> ARRAY[$#{next}]::text[]"], values ++ [path], next + 1}

        _ ->
          {clauses, values, next}
      end

    {clauses, values, _next} =
      case params["repository_slug"] do
        slug when is_binary(slug) and slug != "" ->
          case Scope.repository_for(scope.team_id, slug) do
            {:ok, %{repository_id: repository_id}} ->
              {clauses ++ ["AND s.repository_id = $#{next}::uuid"], values ++ [SymmetryControl.UUID.dump(repository_id)],
               next + 1}

            {:error, _} ->
              {clauses ++ ["AND FALSE"], values, next}
          end

        _ ->
          {clauses, values, next}
      end

    {Enum.join(clauses, "\n      "), values}
  end

  defp memory_filters(scope, params, start_index) do
    {clauses, values, next} =
      {[], [], start_index}
      |> add_uuid_filter(params["project_id"], "n.project_id = $IDX::uuid")
      |> add_uuid_filter(params["author"], "r.authored_by_user_id = $IDX::uuid")
      |> add_since_memory(params["since"])
      |> add_harness_memory(params["harness"])

    {clauses, values, next} =
      case params["repository_slug"] do
        slug when is_binary(slug) and slug != "" ->
          case Scope.repository_for(scope.team_id, slug) do
            {:ok, %{project_id: project_id}} ->
              {clauses ++ ["AND n.project_id = $#{next}::uuid"], values ++ [SymmetryControl.UUID.dump(project_id)],
               next + 1}

            {:error, _} ->
              {clauses ++ ["AND FALSE"], values, next}
          end

        _ ->
          {clauses, values, next}
      end

    {clauses, values, _next} =
      case params["file_path"] do
        path when is_binary(path) and path != "" ->
          {clauses ++
             [
               "AND EXISTS (SELECT 1 FROM memory_revision_inputs mri JOIN collected_turns ct ON ct.id = mri.turn_id WHERE mri.revision_id = r.id AND ct.files_touched @> ARRAY[$#{next}]::text[])"
             ], values ++ [path], next + 1}

        _ ->
          {clauses, values, next}
      end

    {Enum.join(clauses, "\n      "), values}
  end

  defp add_uuid_filter(acc, nil, _sql), do: acc
  defp add_uuid_filter(acc, "", _sql), do: acc

  defp add_uuid_filter({clauses, values, index}, value, sql) when is_binary(value) do
    case Ecto.UUID.dump(value) do
      {:ok, dumped} ->
        {clauses ++ ["AND " <> String.replace(sql, "IDX", Integer.to_string(index))], values ++ [dumped], index + 1}

      :error ->
        {clauses ++ ["AND FALSE"], values, index}
    end
  end

  defp add_uuid_filter({clauses, values, index}, _value, _sql), do: {clauses ++ ["AND FALSE"], values, index}

  defp add_filter(acc, nil, _sql), do: acc
  defp add_filter(acc, "", _sql), do: acc

  defp add_filter({clauses, values, index}, value, sql) do
    {clauses ++ ["AND " <> String.replace(sql, "IDX", Integer.to_string(index))], values ++ [value], index + 1}
  end

  defp add_since_memory(acc, value), do: add_since_column(acc, value, "r.inserted_at")
  defp add_since(acc, value), do: add_since_column(acc, value, "t.occurred_at")

  defp add_since_column(acc, nil, _column), do: acc
  defp add_since_column(acc, "", _column), do: acc

  defp add_since_column({clauses, values, index}, value, column) when is_binary(value) do
    case DateTime.from_iso8601(value) do
      {:ok, datetime, _} ->
        {clauses ++ ["AND #{column} >= $#{index}::timestamptz"], values ++ [datetime], index + 1}

      _ ->
        {clauses ++ ["AND FALSE"], values, index}
    end
  end

  defp add_harness_memory(acc, nil), do: acc
  defp add_harness_memory(acc, ""), do: acc

  defp add_harness_memory({clauses, values, index}, value) when is_binary(value) do
    clause =
      "AND EXISTS (SELECT 1 FROM memory_revision_inputs mri JOIN collected_turns ct ON ct.id = mri.turn_id JOIN collected_sessions cs ON cs.id = ct.session_id WHERE mri.revision_id = r.id AND cs.harness_kind = $#{index})"

    {clauses ++ [clause], values ++ [value], index + 1}
  end

  # Coordinate selectors MUST supply an explicit incarnation_seq.
  defp turn_identity(params, start_index) do
    cond do
      is_binary(params["turn_id"]) and params["turn_id"] != "" ->
        case cast_uuid(params["turn_id"]) do
          {:ok, uuid} -> {:ok, {"AND t.id = $#{start_index}::uuid", [uuid]}}
          :error -> {:error, :invalid}
        end

      is_binary(params["session_id"]) and is_integer(params["incarnation_seq"]) and is_integer(params["turn_seq"]) ->
        case cast_uuid(params["session_id"]) do
          {:ok, uuid} ->
            {:ok,
             {"AND t.session_id = $#{start_index}::uuid AND t.incarnation_seq = $#{start_index + 1} AND t.turn_seq = $#{start_index + 2}",
              [uuid, params["incarnation_seq"], params["turn_seq"]]}}

          :error ->
            {:error, :invalid}
        end

      is_binary(params["session_id"]) and is_integer(params["incarnation_seq"]) and is_integer(params["from_seq"]) ->
        to_seq = params["to_seq"] || params["from_seq"]

        if is_integer(to_seq) and to_seq >= params["from_seq"] do
          case cast_uuid(params["session_id"]) do
            {:ok, uuid} ->
              {:ok,
               {"AND t.session_id = $#{start_index}::uuid AND t.incarnation_seq = $#{start_index + 1} AND t.turn_seq BETWEEN $#{start_index + 2} AND $#{start_index + 3}",
                [uuid, params["incarnation_seq"], params["from_seq"], to_seq]}}

            :error ->
              {:error, :invalid}
          end
        else
          {:error, :invalid}
        end

      true ->
        {:error, :invalid}
    end
  end

  # --- helpers -----------------------------------------------------------

  defp timed_query(sql, values) do
    case Repo.transaction(fn ->
           Repo.query!("SET LOCAL statement_timeout = '1500ms'")
           result = Repo.query!(sql, values)
           Enum.map(result.rows, &Map.new(Enum.zip(result.columns, &1)))
         end) do
      {:ok, rows} -> rows
      {:error, _reason} -> []
    end
  end

  defp timed_query_result(sql, values) do
    Repo.transaction(fn ->
      Repo.query!("SET LOCAL statement_timeout = '1500ms'")
      result = Repo.query!(sql, values)
      Enum.map(result.rows, &Map.new(Enum.zip(result.columns, &1)))
    end)
  rescue
    e in Postgrex.Error ->
      if e.postgres && e.postgres.code == :query_canceled do
        {:error, :search_timeout}
      else
        {:error, :search_failed}
      end
  end

  defp timed_scoped_session(scope, session_uuid) do
    sql = """
    SELECT s.id::text, s.native_session_id, s.harness_kind, s.origin, s.outcome,
           s.git_branch, s.current_incarnation_seq, s.turn_count, s.started_at, s.last_activity_at
    FROM collected_sessions s
    WHERE s.id = $1::uuid AND s.project_id = ANY($2::uuid[])
    LIMIT 1
    """

    sql
    |> timed_query([session_uuid, UUID.dump_all(scope.project_ids)])
    |> List.first()
  end

  defp split_page(rows, limit) do
    if length(rows) > limit do
      {Enum.take(rows, limit), true}
    else
      {rows, false}
    end
  end

  defp turn_hit(row, query, sentinels) do
    content = row["content_text"] || ""
    {snippet, spans, match_field} = SnippetSpans.resolve(content, row, query, @snippet_bytes, sentinels)

    %{
      "turn_id" => row["id"],
      "session_id" => row["session_id"],
      "incarnation_seq" => row["incarnation_seq"],
      "turn_seq" => row["turn_seq"],
      "role" => row["role"],
      "harness_kind" => row["harness_kind"],
      "project_id" => row["project_id"],
      "user_id" => row["user_id"],
      "tool_name" => row["tool_name"],
      "files_touched" => Enum.take(row["files_touched"] || [], 30),
      "occurred_at" => iso(row["occurred_at"]),
      "snippet" => snippet,
      "spans" => spans,
      "match_field" => match_field,
      "matched_in" => match_field,
      "portal_path" =>
        "/portal/archive/#{row["session_id"]}?incarnation=#{row["incarnation_seq"]}#turn-#{row["turn_seq"]}"
    }
  end

  defp snippet(content, query, max_bytes), do: SnippetSpans.snippet(content, query, max_bytes)

  defp filter_with_budget(rows, fun, deadline, clock) do
    {rev_matched, resume_seq} =
      Enum.reduce_while(rows, {[], nil}, fn row, {acc, _resume} ->
        if clock.() >= deadline do
          {:halt, {acc, row["turn_seq"]}}
        else
          if fun.(row["content_text"] || "", row["tool_name"] || "") do
            {:cont, {[row | acc], nil}}
          else
            {:cont, {acc, nil}}
          end
        end
      end)

    {Enum.reverse(rev_matched), resume_seq}
  end

  defp scan_budget_ms do
    Application.get_env(:symmetry_control, :archive_scan_budget_ms, @default_scan_budget_ms)
  end

  defp scan_clock do
    Application.get_env(:symmetry_control, :archive_scan_clock) ||
      fn -> System.monotonic_time(:millisecond) end
  end

  defp parse_scan_cursor(nil), do: {:ok, {:offset, 0}}
  defp parse_scan_cursor(""), do: {:ok, {:offset, 0}}

  defp parse_scan_cursor("s:" <> rest) do
    case Integer.parse(rest) do
      {int, ""} when int >= 1 and int <= @max_pg_int -> {:ok, {:seq, int}}
      _ -> {:error, :invalid_cursor}
    end
  end

  defp parse_scan_cursor(value) do
    case parse_offset(value) do
      {:ok, int} -> {:ok, {:offset, int}}
      error -> error
    end
  end

  defp linear_matcher(pattern), do: ScanGrammar.compile(pattern)

  defp normalize_role_filter(nil), do: []
  defp normalize_role_filter(""), do: []

  defp normalize_role_filter(role) when is_binary(role) do
    if role in ~w(user assistant tool_call tool_result compaction), do: [role], else: []
  end

  defp normalize_role_filter(roles) when is_list(roles) do
    Enum.filter(roles, &(&1 in ~w(user assistant tool_call tool_result compaction)))
  end

  defp normalize_role_filter(_), do: []

  defp cast_uuid(value) when is_binary(value) do
    case Ecto.UUID.dump(value) do
      {:ok, dumped} -> {:ok, dumped}
      :error -> :error
    end
  end

  defp cast_uuid(_), do: :error

  defp parse_offset(nil), do: {:ok, 0}
  defp parse_offset(""), do: {:ok, 0}

  defp parse_offset(value) when is_integer(value) and value >= 0 and value <= @max_pg_int, do: {:ok, value}

  defp parse_offset(value) when is_binary(value) do
    case Integer.parse(value) do
      {int, ""} when int >= 0 and int <= @max_pg_int -> {:ok, int}
      _ -> {:error, :invalid_cursor}
    end
  end

  defp parse_offset(_), do: {:error, :invalid_cursor}

  defp clamp_limit(nil, default), do: default
  defp clamp_limit(value, default) when not is_integer(value), do: default
  defp clamp_limit(value, _default), do: min(max(value, 1), 20)

  defp iso(nil), do: nil
  defp iso(%DateTime{} = dt), do: DateTime.to_iso8601(dt)
  defp iso(other), do: to_string(other)
end
