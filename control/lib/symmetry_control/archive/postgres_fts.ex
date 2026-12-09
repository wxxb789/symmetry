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

  import Ecto.Query

  alias SymmetryControl.Archive.Bounds
  alias SymmetryControl.Archive.CollectedSession
  alias SymmetryControl.Archive.CollectedTurn
  alias SymmetryControl.Archive.Scope
  alias SymmetryControl.Repo

  @snippet_bytes 240
  @outline_preview 120

  @impl true
  def search_turns(scope, params) do
    limit = clamp_limit(params["limit"], 20)
    offset = clamp_offset(params["cursor"])
    {where, values} = turn_filters(scope, params, 3)

    sql = """
    SELECT t.id::text, t.session_id::text, t.incarnation_seq, t.turn_seq, t.role,
           t.occurred_at, t.files_touched, t.tool_name, t.content_text,
           s.harness_kind, s.project_id::text, s.user_id::text,
           ts_rank_cd(t.search_tsv, q.tsq) AS rank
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
    LIMIT #{limit} OFFSET #{offset}
    """

    rows = timed_query(sql, [params["query"], Enum.map(scope.project_ids, &dump_uuid/1) | values])
    {:ok, Enum.map(rows, &turn_hit(&1, params["query"]))}
  end

  @impl true
  def search_sessions(scope, params) do
    limit = clamp_limit(params["limit"], 20)
    offset = clamp_offset(params["cursor"])
    {where, values} = turn_filters(scope, params, 3)

    sql = """
    SELECT s.id::text, s.native_session_id, s.harness_kind, s.harness_version, s.origin,
           s.origin_kind, s.git_branch, s.head_oid, s.outcome, s.project_id::text,
           s.user_id::text, s.turn_count, s.started_at, s.last_activity_at, s.is_quarantined,
           max(ts_rank_cd(t.search_tsv, q.tsq)) AS rank,
           count(*) AS matching_turns,
           (array_agg(t.files_touched ORDER BY ts_rank_cd(t.search_tsv, q.tsq) DESC))[1] AS files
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
    ORDER BY rank DESC, s.last_activity_at DESC
    LIMIT #{limit} OFFSET #{offset}
    """

    rows = timed_query(sql, [params["query"], Enum.map(scope.project_ids, &dump_uuid/1) | values])

    {:ok,
     Enum.map(rows, fn row ->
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
         "started_at" => iso(row["started_at"]),
         "last_activity_at" => iso(row["last_activity_at"]),
         "matching_turns" => row["matching_turns"],
         "files_touched" => Enum.take(row["files"] || [], 30)
       }
     end)}
  end

  @impl true
  def search_memories(scope, params) do
    limit = clamp_limit(params["limit"], 20)
    offset = clamp_offset(params["cursor"])
    {where, values} = memory_filters(scope, params, 3)

    sql = """
    SELECT DISTINCT ON (n.id)
           n.id::text AS note_id, n.slug, n.category, n.state, n.project_id::text,
           r.id::text AS revision_id, r.revision, r.title, r.summary_line, r.body_markdown,
           r.human_verified, r.inserted_at,
           ts_rank_cd(to_tsvector('english', coalesce(r.title, '') || ' ' || coalesce(r.summary_line, '') || ' ' || coalesce(r.body_markdown, '')), q.tsq) AS rank
    FROM memory_notes n
    JOIN memory_revisions r ON r.note_id = n.id
    CROSS JOIN LATERAL (
      SELECT websearch_to_tsquery('english', $1) || websearch_to_tsquery('simple', $1) AS tsq
    ) q
    WHERE NOT r.is_quarantined
      AND n.state IN ('active', 'proposed_conflict')
      AND n.project_id = ANY($2::uuid[])
      #{where}
      AND to_tsvector('english', coalesce(r.title, '') || ' ' || coalesce(r.summary_line, '') || ' ' || coalesce(r.body_markdown, '')) @@ q.tsq
    ORDER BY n.id, r.revision DESC
    LIMIT #{limit} OFFSET #{offset}
    """

    rows = timed_query(sql, [params["query"], Enum.map(scope.project_ids, &dump_uuid/1) | values])

    {:ok,
     rows
     |> Enum.sort_by(& &1["rank"], :desc)
     |> Enum.map(fn row ->
       %{
         "note_id" => row["note_id"],
         "revision_id" => row["revision_id"],
         "slug" => row["slug"],
         "category" => row["category"],
         "state" => row["state"],
         "project_id" => row["project_id"],
         "title" => row["title"],
         "summary_line" => row["summary_line"],
         "body_markdown" => truncate(row["body_markdown"] || "", 512),
         "human_verified" => row["human_verified"],
         "snippet" => snippet(row["body_markdown"] || "", params["query"], @snippet_bytes)
       }
     end)}
  end

  @impl true
  def get_turn(scope, params) do
    limit = min(max(params["limit"] || 1, 1), 5)
    {where, values} = turn_identity(params, 2)

    if where == "" do
      {:error, :invalid}
    else
      sql = """
      SELECT t.id::text, t.session_id::text, t.incarnation_seq, t.turn_seq, t.role,
             t.native_entry_id, t.tool_name, t.files_touched, t.content_text,
             t.structured_payload, t.occurred_at, t.is_quarantined, t.is_imported_seed,
             t.payload_expired_at, s.project_id::text, s.harness_kind, s.native_session_id
      FROM collected_turns t
      JOIN collected_sessions s ON s.id = t.session_id
      WHERE s.project_id = ANY($1::uuid[])
        #{where}
      ORDER BY t.incarnation_seq, t.turn_seq
      LIMIT #{limit}
      """

      rows = timed_query(sql, [Enum.map(scope.project_ids, &dump_uuid/1) | values])

      case rows do
        [] ->
          {:error, :not_found}

        rows ->
          if Enum.any?(rows, & &1["is_quarantined"]) do
            {:error, :quarantined}
          else
            {:ok,
             Enum.map(rows, fn row ->
               {text, truncated?, total} = Bounds.truncate_text(row["content_text"] || "", 16_384)

               %{
                 "turn_id" => row["id"],
                 "session_id" => row["session_id"],
                 "incarnation_seq" => row["incarnation_seq"],
                 "turn_seq" => row["turn_seq"],
                 "role" => row["role"],
                 "harness_kind" => row["harness_kind"],
                 "tool_name" => row["tool_name"],
                 "files_touched" => row["files_touched"] || [],
                 "content_text" => text,
                 "structured_payload" => row["structured_payload"],
                 "occurred_at" => iso(row["occurred_at"]),
                 "is_imported_seed" => row["is_imported_seed"],
                 "payload_expired_at" => iso(row["payload_expired_at"]),
                 "truncated" => truncated?,
                 "total_bytes" => total,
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

    if is_nil(session_id) do
      {:error, :invalid}
    else
      session = scoped_session(scope, session_id)

      if session == nil do
        {:error, :not_found}
      else
        incarnation = params["incarnation_seq"] || session.current_incarnation_seq
        from_seq = params["from_seq"] || 1
        to_seq = params["to_seq"] || 2_147_483_647
        limit = clamp_limit(params["limit"], 20)

        rows =
          Repo.all(
            from t in CollectedTurn,
              where:
                t.session_id == ^session.id and t.incarnation_seq == ^incarnation and
                  t.turn_seq >= ^from_seq and t.turn_seq <= ^to_seq and not t.is_quarantined and
                  not t.is_imported_seed,
              order_by: [asc: t.turn_seq],
              limit: 500
          )

        matcher = matcher(params["keyword_or_re2"])

        case matcher do
          {:ok, fun} ->
            hits =
              rows
              |> Enum.filter(fn row -> fun.(row.content_text || "", row.tool_name || "") end)
              |> Enum.take(limit)
              |> Enum.map(fn row ->
                %{
                  "turn_id" => row.id,
                  "session_id" => row.session_id,
                  "incarnation_seq" => row.incarnation_seq,
                  "turn_seq" => row.turn_seq,
                  "role" => row.role,
                  "preview" => (row.content_text || "") |> Bounds.truncate_text(160) |> elem(0)
                }
              end)

            {:ok, hits}

          {:error, _} ->
            {:error, :invalid}
        end
      end
    end
  end

  @impl true
  def sketch(scope, params) do
    session_id = params["session_id"] || params["session"]

    case session_id && scoped_session(scope, session_id) do
      nil ->
        {:error, :not_found}

      session ->
        incarnation = params["incarnation_seq"] || session.current_incarnation_seq

        turns =
          Repo.all(
            from t in CollectedTurn,
              where: t.session_id == ^session.id and t.incarnation_seq == ^incarnation and not t.is_quarantined,
              order_by: [asc: t.turn_seq],
              limit: 60
          )

        files =
          turns
          |> Enum.flat_map(& &1.files_touched)
          |> Enum.uniq()
          |> Enum.take(30)

        then(
          %{
            "session_id" => session.id,
            "native_session_id" => session.native_session_id,
            "harness_kind" => session.harness_kind,
            "origin" => session.origin,
            "outcome" => session.outcome,
            "git_branch" => session.git_branch,
            "incarnation_seq" => incarnation,
            "current_incarnation_seq" => session.current_incarnation_seq,
            "turn_count" => session.turn_count,
            "started_at" => iso(session.started_at),
            "last_activity_at" => iso(session.last_activity_at),
            "files_touched" => files,
            "outline" =>
              Enum.map(turns, fn row ->
                %{
                  "turn_id" => row.id,
                  "turn_seq" => row.turn_seq,
                  "role" => row.role,
                  "preview" => (row.content_text || "") |> Bounds.truncate_text(@outline_preview) |> elem(0)
                }
              end)
          },
          &{:ok, &1}
        )
    end
  end

  @impl true
  def room_turns(scope, params) do
    workroom_id = params["workroom_id"]
    from_seq = params["from_seq"] || 0
    to_seq = params["to_seq"] || 0
    limit = min(max(params["limit"] || 20, 1), 20)

    if is_nil(workroom_id) or to_seq < from_seq do
      {:error, :invalid}
    else
      owns =
        Repo.one(
          from w in "workrooms",
            join: p in "projects",
            on: p.id == w.project_id,
            where: w.id == type(^workroom_id, :binary_id) and p.team_id == type(^scope.team_id, :binary_id),
            select: w.id
        )

      if owns == nil do
        {:error, :not_found}
      else
        rows =
          Repo.query!(
            """
            SELECT e.seq, e.id::text, e.kind, e.author_kind, e.author_user_id::text, e.payload,
                   e.occurred_at, e.archive_turn_id::text, e.archive_session_id::text,
                   e.archive_incarnation_seq, e.archive_turn_seq
            FROM room_events e
            LEFT JOIN collected_turns t ON t.id = e.archive_turn_id
            WHERE e.workroom_id = $1::uuid AND e.seq >= $2 AND e.seq <= $3
              AND NOT e.is_quarantined
              AND (e.archive_turn_id IS NULL OR NOT t.is_quarantined)
            ORDER BY e.seq ASC
            LIMIT #{limit}
            """,
            [dump_uuid(workroom_id), from_seq, to_seq]
          )

        {:ok,
         Enum.map(rows.rows, fn row ->
           [seq, id, kind, author_kind, author_user_id, payload, occurred_at, turn_id, session_id, inc, turn_seq] =
             row

           %{
             "seq" => seq,
             "event_id" => id,
             "kind" => kind,
             "author_kind" => author_kind,
             "author_user_id" => author_user_id,
             "payload" => payload,
             "occurred_at" => iso(occurred_at),
             "archive_turn_id" => turn_id,
             "archive_session_id" => session_id,
             "archive_incarnation_seq" => inc,
             "archive_turn_seq" => turn_seq
           }
         end)}
      end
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
              {clauses ++ ["AND s.repository_id = $#{next}::uuid"], values ++ [dump_uuid(repository_id)], next + 1}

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
              {clauses ++ ["AND n.project_id = $#{next}::uuid"], values ++ [dump_uuid(project_id)], next + 1}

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
               "EXISTS (SELECT 1 FROM memory_revision_inputs mri JOIN collected_turns ct ON ct.id = mri.turn_id WHERE mri.revision_id = r.id AND ct.files_touched @> ARRAY[$#{next}]::text[])"
             ], values ++ [path], next + 1}

        _ ->
          {clauses, values, next}
      end

    {Enum.join(clauses, "\n      "), values}
  end

  defp add_uuid_filter(acc, nil, sql), do: add_filter(acc, nil, sql)
  defp add_uuid_filter(acc, "", sql), do: add_filter(acc, "", sql)
  defp add_uuid_filter(acc, value, sql), do: add_filter(acc, dump_uuid(value), sql)

  defp add_filter(acc, nil, _sql), do: acc
  defp add_filter(acc, "", _sql), do: acc

  defp add_filter({clauses, values, index}, value, sql) do
    {clauses ++ ["AND " <> String.replace(sql, "IDX", Integer.to_string(index))], values ++ [value], index + 1}
  end

  defp add_since_memory(acc, nil), do: acc

  defp add_since_memory({clauses, values, index}, value) when is_binary(value) do
    case DateTime.from_iso8601(value) do
      {:ok, datetime, _} ->
        {clauses ++ ["AND r.inserted_at >= $#{index}::timestamptz"], values ++ [datetime], index + 1}

      _ ->
        {clauses ++ ["AND FALSE"], values, index}
    end
  end

  defp add_harness_memory(acc, nil), do: acc

  defp add_harness_memory({clauses, values, index}, value) when is_binary(value) do
    clause =
      "AND EXISTS (SELECT 1 FROM memory_revision_inputs mri JOIN collected_turns ct ON ct.id = mri.turn_id JOIN collected_sessions cs ON cs.id = ct.session_id WHERE mri.revision_id = r.id AND cs.harness_kind = $#{index})"

    {clauses ++ [clause], values ++ [value], index + 1}
  end

  defp add_since({clauses, values, index}, nil), do: {clauses, values, index}

  defp add_since({clauses, values, index}, value) when is_binary(value) do
    case DateTime.from_iso8601(value) do
      {:ok, datetime, _} ->
        {clauses ++ ["AND t.occurred_at >= $#{index}::timestamptz"], values ++ [datetime], index + 1}

      _ ->
        {clauses ++ ["AND FALSE"], values, index}
    end
  end

  defp turn_identity(params, start_index) do
    cond do
      is_binary(params["turn_id"]) and params["turn_id"] != "" ->
        {"AND t.id = $#{start_index}::uuid", [dump_uuid(params["turn_id"])]}

      is_binary(params["session_id"]) and is_integer(params["turn_seq"]) ->
        if is_integer(params["incarnation_seq"]) do
          {"AND t.session_id = $#{start_index}::uuid AND t.incarnation_seq = $#{start_index + 1} AND t.turn_seq = $#{start_index + 2}",
           [dump_uuid(params["session_id"]), params["incarnation_seq"], params["turn_seq"]]}
        else
          {"AND t.session_id = $#{start_index}::uuid AND t.turn_seq = $#{start_index + 1}",
           [dump_uuid(params["session_id"]), params["turn_seq"]]}
        end

      is_binary(params["session_id"]) and is_integer(params["from_seq"]) ->
        to_seq = params["to_seq"] || params["from_seq"]
        incarnation = params["incarnation_seq"]

        if is_integer(incarnation) do
          {"AND t.session_id = $#{start_index}::uuid AND t.incarnation_seq = $#{start_index + 1} AND t.turn_seq BETWEEN $#{start_index + 2} AND $#{start_index + 3}",
           [dump_uuid(params["session_id"]), incarnation, params["from_seq"], to_seq]}
        else
          {"AND t.session_id = $#{start_index}::uuid AND t.turn_seq BETWEEN $#{start_index + 1} AND $#{start_index + 2}",
           [dump_uuid(params["session_id"]), params["from_seq"], to_seq]}
        end

      true ->
        {"", []}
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

  defp scoped_session(scope, session_id) do
    Repo.one(
      from s in CollectedSession,
        where: s.id == ^session_id and s.project_id in ^scope.project_ids,
        limit: 1
    )
  end

  defp turn_hit(row, query) do
    {snippet, spans} = snippet_with_spans(row["content_text"] || "", query, @snippet_bytes)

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
      "portal_path" =>
        "/portal/archive/#{row["session_id"]}?incarnation=#{row["incarnation_seq"]}#turn-#{row["turn_seq"]}"
    }
  end

  defp snippet_with_spans(content, query, max_bytes) do
    terms = query_terms(query)
    lowered = String.downcase(content)

    anchor =
      Enum.find_value(terms, 0, fn term ->
        case :binary.match(lowered, term) do
          {index, _length} -> max(index - div(max_bytes, 3), 0)
          :nomatch -> nil
        end
      end)

    start = max(anchor || 0, 0)
    start = if start >= byte_size(content), do: 0, else: valid_start(content, start)
    {text, _truncated, _total} = Bounds.truncate_text(binary_part(content, start, byte_size(content) - start), max_bytes)

    spans =
      terms
      |> Enum.flat_map(fn term ->
        case :binary.match(String.downcase(text), term) do
          {index, length} ->
            [[char_offset(text, index), char_offset(text, index + length)]]

          :nomatch ->
            []
        end
      end)
      |> Enum.uniq()

    {text, spans}
  end

  defp snippet(content, query, max_bytes) do
    {text, _spans} = snippet_with_spans(content, query, max_bytes)
    text
  end

  defp query_terms(query) when is_binary(query) do
    query
    |> String.downcase()
    |> String.replace(~r/["()*:^|&!-]+/u, " ")
    |> String.split(~r/\s+/u, trim: true)
    |> Enum.reject(&(byte_size(&1) < 2))
    |> Enum.uniq()
    |> Enum.take(8)
  end

  defp char_offset(text, byte_index) do
    text |> binary_part(0, min(byte_index, byte_size(text))) |> String.length()
  end

  defp valid_start(text, index) do
    if byte_size(text) > index and :binary.at(text, index) in 0x80..0xBF, do: valid_start(text, index - 1), else: index
  end

  defp matcher(nil), do: {:error, :invalid}
  defp matcher(""), do: {:error, :invalid}

  defp matcher(pattern) when is_binary(pattern) do
    case :re.compile(pattern, [:unicode]) do
      {:ok, compiled} ->
        options = [{:capture, :none}, {:match_limit, 200_000}, {:match_limit_recursion, 1_000}]

        {:ok,
         fn text, tool ->
           :re.run(text, compiled, options) != :nomatch or
             :re.run(tool, compiled, options) != :nomatch
         end}

      {:error, _} ->
        # A literal keyword that is not valid regex syntax is matched verbatim.
        {:ok, fn text, tool -> String.contains?(text, pattern) or String.contains?(tool, pattern) end}
    end
  end

  defp matcher(_), do: {:error, :invalid}

  defp clamp_offset(nil), do: 0
  defp clamp_offset(value) when is_integer(value), do: max(value, 0)

  defp clamp_offset(value) when is_binary(value) do
    case Integer.parse(value) do
      {int, ""} -> max(int, 0)
      _ -> 0
    end
  end

  defp clamp_offset(_), do: 0

  defp clamp_limit(nil, default), do: default
  defp clamp_limit(value, default) when not is_integer(value), do: default
  defp clamp_limit(value, _default), do: min(max(value, 1), 20)

  defp truncate(text, max) do
    text |> Bounds.truncate_text(max) |> elem(0)
  end

  defp dump_uuid(<<_::128>> = value), do: value
  defp dump_uuid(value) when is_binary(value), do: Ecto.UUID.dump!(value)
  defp dump_uuid(value), do: value

  defp iso(nil), do: nil
  defp iso(%DateTime{} = value), do: DateTime.to_iso8601(value)
  defp iso(value) when is_binary(value), do: value
  defp iso(_), do: nil
end
