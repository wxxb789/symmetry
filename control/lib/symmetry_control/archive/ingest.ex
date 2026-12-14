defmodule SymmetryControl.Archive.Ingest do
  @moduledoc """
  Server-authoritative archive ingest.

  `POST /api/v2/archive/ingest` authenticates an enrolled instance and derives
  `(instance_id, user_id, origin_kind)` from the durable instance row. The wire
  never carries a user identity.

  - Durable `(instance_id, batch_id)` receipts bind the canonical request digest
    to the exact response so replays stay idempotent even after retention, while
    reusing `batch_id` with a different body fails with `:batch_id_conflict`.
  - Turns are immutable and matched strictly on `(session_id, incarnation_seq,
    turn_seq)` (never across sibling incarnations). A source-to-Control
    incarnation map keeps subsequent appends aligned after a conflict bump.
  - Imported seed turns (`is_imported_seed = true`) are excluded from
    `turn_count`, token/cost rollups, search, and Dreaming.
  """

  import Ecto.Query

  alias SymmetryControl.Archive.Bounds
  alias SymmetryControl.Archive.CollectedSession
  alias SymmetryControl.Archive.CollectedTurn
  alias SymmetryControl.Archive.Scope
  alias SymmetryControl.Archive.UUID
  alias SymmetryControl.CanonicalJson
  alias SymmetryControl.Repo

  @max_files 128
  @max_path_bytes 512
  @max_files_text_bytes 4096
  @max_pg_int 2_147_483_647
  @terminal_outcomes ~w(succeeded failed aborted)

  @type result ::
          {:ok, map()}
          | {:error,
             :instance_mismatch
             | :project_unresolved
             | :project_mismatch
             | :run_project_mismatch
             | :batch_id_conflict
             | :batch_id_required
             | :incarnation_overflow
             | :structured_payload_too_large
             | :invalid_timestamp
             | :invalid_digest
             | :invalid_turn
             | :not_instance}

  @spec ingest(term(), map()) :: result()
  def ingest(credential, %{"instance_id" => instance_id, "batch_id" => batch_id, "sessions" => sessions} = body)
      when is_binary(batch_id) and batch_id != "" and is_list(sessions) do
    with :ok <- authorize(credential, instance_id),
         {:ok, team_id} <- Scope.team_id(credential) do
      origin_kind = origin_kind(credential)
      body_sha = CanonicalJson.sha256(body)

      fn ->
        case check_receipt!(instance_id, batch_id, body_sha) do
          {:replay, stored_response} ->
            stored_response

          :new ->
            results = ingest_sessions_in_lock_order!(credential, team_id, origin_kind, sessions)

            response = %{
              "schema_version" => "symmetry.v2.archive_ingest_response",
              "batch_id" => batch_id,
              "replayed" => Enum.all?(results, & &1.replayed),
              "sessions" => Enum.map(results, & &1.response)
            }

            persist_receipt!(instance_id, batch_id, body_sha, response)
            response
        end
      end
      |> Repo.transaction()
      |> unwrap_transaction()
    end
  end

  def ingest(_credential, %{"instance_id" => _, "sessions" => sessions}) when is_list(sessions) do
    {:error, :batch_id_required}
  end

  def ingest(_credential, _body), do: {:error, :project_unresolved}

  defp authorize(%{kind: :instance_token, instance_id: instance_id, user_id: user_id, record: record}, wire_id) do
    if instance_id == wire_id and record.owner_user_id == user_id, do: :ok, else: {:error, :instance_mismatch}
  end

  defp authorize(_credential, _wire_id), do: {:error, :not_instance}

  defp origin_kind(%{record: %{instance_kind: "automation"}}), do: "automation"
  defp origin_kind(_credential), do: "human"

  defp unwrap_transaction({:ok, result}), do: {:ok, result}
  defp unwrap_transaction({:error, reason}), do: {:error, normalize_error(reason)}

  defp normalize_error({:invalid_turn, errors}) when is_list(errors) do
    if Keyword.has_key?(errors, :structured_payload),
      do: :structured_payload_too_large,
      else: :invalid_turn
  end

  defp normalize_error({:invalid_turn, _errors}), do: :invalid_turn
  defp normalize_error(reason) when is_atom(reason), do: reason
  defp normalize_error(_other), do: :invalid_turn

  defp check_receipt!(instance_id, batch_id, body_sha) do
    inst_uuid = SymmetryControl.UUID.dump(instance_id)
    batch_uuid = cast_uuid!(batch_id, :invalid_turn)

    # Advisory lock scoped to (instance_id, batch_id) serializes concurrent first-writes of the same batch_id.
    lock_key = :erlang.phash2({instance_id, batch_id}, 2_147_483_647)
    Repo.query!("SELECT pg_advisory_xact_lock($1)", [lock_key])

    case Repo.query!(
           """
           SELECT request_body_sha256, response_json
           FROM collected_ingest_receipts
           WHERE instance_id = $1::uuid AND batch_id = $2::uuid
           """,
           [inst_uuid, batch_uuid]
         ) do
      %{rows: [[stored_sha, stored_response]]} ->
        if Plug.Crypto.secure_compare(stored_sha, body_sha) do
          {:replay, Map.put(stored_response, "replayed", true)}
        else
          Repo.rollback(:batch_id_conflict)
        end

      %{rows: []} ->
        :new
    end
  end

  defp persist_receipt!(instance_id, batch_id, body_sha, response) do
    Repo.query!(
      """
      INSERT INTO collected_ingest_receipts (instance_id, batch_id, request_body_sha256, response_json)
      VALUES ($1::uuid, $2::uuid, $3, $4::jsonb)
      """,
      [SymmetryControl.UUID.dump(instance_id), cast_uuid!(batch_id, :invalid_turn), body_sha, response]
    )
  end

  # P2-6: Upsert and pre-lock ALL sessions in this batch in canonical ascending
  # session UUID order (matching Quarantine's `turns -> sessions` ascending UUID
  # lock order) and lock runs in ascending run UUID order BEFORE locking
  # sessions so reversed multi-session `[B, A]` vs `[A, B]` batches NEVER
  # deadlock with each other or with Quarantine. Outward response ordering still
  # preserves the caller's exact wire session order.
  defp ingest_sessions_in_lock_order!(credential, team_id, origin_kind, sessions) do
    prepared =
      sessions
      |> Enum.with_index()
      |> Enum.map(fn {session, idx} ->
        repository_slug = session["repository_slug"]

        project_ctx =
          case Scope.resolve_project(team_id, nil, repository_slug) do
            {:ok, ctx} -> ctx
            {:error, _} -> Repo.rollback(:project_unresolved)
          end

        %{
          idx: idx,
          session: session,
          project_ctx: project_ctx,
          started_at: parse_time!(session["started_at"]),
          last_activity_at: parse_time!(session["last_activity_at"])
        }
      end)

    # Lock runs FIRST in ascending run UUID order (`run -> session` global order).
    run_infos_by_idx =
      prepared
      |> Enum.sort_by(fn entry -> entry.session["run_id"] || "" end)
      |> Map.new(fn entry ->
        {entry.idx, resolve_run!(credential.instance_id, entry.project_ctx.project_id, entry.session)}
      end)

    # P2-6: NEVER run INSERT ... ON CONFLICT DO UPDATE before acquiring canonical
    # ascending UUID locks (that would lock existing sessions in native-key order
    # and invert Quarantine's ascending UUID order). Instead:
    # 1. Read-only SELECT existing session UUIDs (zero row locks).
    # 2. Insert genuinely new sessions with ON CONFLICT DO NOTHING (zero update
    #    locks on existing rows), then re-SELECT so ALL session UUIDs are resolved.
    # 3. Acquire FOR UPDATE locks in canonical ascending session UUID order.
    # 4. Apply metadata UPDATEs only after canonical UUID locks are held.
    resolved_ids_by_key =
      resolve_or_insert_session_ids!(credential, origin_kind, prepared, run_infos_by_idx)

    meta_by_idx =
      Map.new(prepared, fn entry ->
        key = {entry.session["harness_kind"], entry.session["native_session_id"]}
        run_info = Map.fetch!(run_infos_by_idx, entry.idx)
        outcome = derive_outcome(entry.session, run_info)
        {entry.idx, %{session_id: Map.fetch!(resolved_ids_by_key, key), run_info: run_info, outcome: outcome}}
      end)

    # Pre-lock ALL session rows in ascending session UUID order matching Quarantine!
    session_ids =
      meta_by_idx
      |> Map.values()
      |> Enum.map(& &1.session_id)
      |> Enum.uniq()
      |> Enum.sort()

    locked_by_id =
      if session_ids == [] do
        %{}
      else
        from(s in CollectedSession,
          where: s.id in ^session_ids,
          order_by: [asc: s.id],
          lock: "FOR UPDATE"
        )
        |> Repo.all()
        |> Map.new(&{&1.id, &1})
      end

    :telemetry.execute(
      [:symmetry_control, :archive, :ingest, :sessions_locked],
      %{count: length(session_ids)},
      %{session_ids: session_ids}
    )

    # Apply metadata updates and ingest turns strictly in ascending session UUID
    # order while holding the canonical FOR UPDATE locks, then restore wire order.
    prepared
    |> Enum.sort_by(fn entry -> Map.fetch!(meta_by_idx, entry.idx).session_id end)
    |> Enum.map(fn entry ->
      meta = Map.fetch!(meta_by_idx, entry.idx)
      locked = Map.fetch!(locked_by_id, meta.session_id)

      if locked.project_id != entry.project_ctx.project_id do
        Repo.rollback(:project_mismatch)
      end

      if not is_nil(locked.repository_id) and not is_nil(entry.project_ctx.repository_id) and
           locked.repository_id != entry.project_ctx.repository_id do
        Repo.rollback(:project_mismatch)
      end

      locked = update_locked_session_metadata!(locked, entry)
      {entry.idx, ingest_locked_session!(locked, entry.project_ctx, meta.run_info, meta.outcome, entry.session)}
    end)
    |> Enum.sort_by(&elem(&1, 0))
    |> Enum.map(&elem(&1, 1))
  end

  defp ingest_locked_session!(locked, project_ctx, run_info, outcome, session) do
    if locked.project_id != project_ctx.project_id do
      Repo.rollback(:project_mismatch)
    end

    if not is_nil(locked.repository_id) and not is_nil(project_ctx.repository_id) and
         locked.repository_id != project_ctx.repository_id do
      Repo.rollback(:project_mismatch)
    end

    seed_info = resolve_seed!(locked, session)

    incoming = session["turns"] || []
    inc_map = load_incarnation_map(locked.id)

    {inserted, final_inc_map, max_incarnation} =
      ingest_turns!(locked, incoming, inc_map, seed_info)

    persist_incarnation_map!(locked.id, inc_map, final_inc_map)

    new_rows = Enum.reject(inserted, fn {_row, _turn, replayed} -> replayed end)
    effective_incarnation = max(locked.current_incarnation_seq, max_incarnation)

    update_session_aggregates!(locked, new_rows, effective_incarnation, outcome)
    maybe_segment!(locked, run_info, inserted)

    response = %{
      "session_id" => locked.id,
      "harness_kind" => locked.harness_kind,
      "native_session_id" => locked.native_session_id,
      "incarnation_seq" => effective_incarnation,
      "turns" =>
        Enum.map(inserted, fn {row, turn, replayed} ->
          %{
            "turn_id" => row.id,
            "source_incarnation_seq" => validate_pg_int!(turn["incarnation_seq"]),
            "incarnation_seq" => row.incarnation_seq,
            "turn_seq" => row.turn_seq,
            "replayed" => replayed
          }
        end)
    }

    %{response: response, replayed: new_rows == []}
  end

  defp resolve_run!(instance_id, project_id, session) do
    run_id = session["run_id"]

    if is_binary(run_id) and run_id != "" and session["origin"] == "symmetry_run" do
      run_uuid = cast_uuid!(run_id, :invalid_turn)

      case Repo.query!(
             """
             SELECT r.id::text, r.state, w.project_id::text
             FROM runs r
             JOIN execution_requests er ON er.id = r.execution_request_id
             JOIN workrooms w ON w.id = er.workroom_id
             WHERE r.id = $1::uuid AND r.instance_id = $2::uuid
             FOR SHARE OF r
             """,
             [run_uuid, SymmetryControl.UUID.dump(instance_id)]
           ) do
        %{rows: [[id, state, run_project_id]]} ->
          if run_project_id != project_id do
            Repo.rollback(:run_project_mismatch)
          end

          %{run_id: id, state: state}

        %{rows: []} ->
          Repo.rollback(:run_project_mismatch)
      end
    end
  end

  defp derive_outcome(_session, %{state: run_state}) when run_state in @terminal_outcomes, do: run_state

  # Never accept client-supplied outcome for a nonterminal managed run; the
  # authoritative run state owns terminal outcome propagation.
  defp derive_outcome(_session, %{state: _nonterminal}), do: nil

  defp derive_outcome(session, nil) do
    case session["outcome"] do
      value when value in ~w(active succeeded failed aborted unknown) -> value
      _ -> nil
    end
  end

  defp resolve_seed!(session, incoming_session) do
    native_source = incoming_session["seeded_from_session_id"]
    source_harness = incoming_session["seeded_from_harness_kind"]

    if is_binary(native_source) and native_source != "" do
      base =
        from s in CollectedSession,
          where:
            s.instance_id == ^session.instance_id and s.native_session_id == ^native_source and
              s.id != ^session.id,
          order_by: [desc: s.last_activity_at],
          limit: 2,
          select: s.id

      query =
        if is_binary(source_harness) and source_harness != "" do
          where(base, [s], s.harness_kind == ^source_harness)
        else
          base
        end

      case Repo.all(query) do
        [source_id] ->
          seeded_up_to = incoming_session["seeded_up_to_turn_seq"]

          seeded_inc =
            translate_source_incarnation(source_id, incoming_session["seeded_from_incarnation_seq"], seeded_up_to)

          Repo.update_all(
            from(s in CollectedSession, where: s.id == ^session.id),
            set: [
              seeded_from_session_id: source_id,
              seeded_from_incarnation_seq: seeded_inc,
              seeded_up_to_turn_seq: seeded_up_to
            ]
          )

          %{
            source_id: source_id,
            seeded_incarnation: seeded_inc,
            seeded_up_to: seeded_up_to,
            target_incarnation: incoming_target_incarnation(incoming_session)
          }

        _ ->
          %{source_id: nil, seeded_incarnation: nil, seeded_up_to: nil, target_incarnation: nil}
      end
    else
      %{
        source_id: session.seeded_from_session_id,
        seeded_incarnation: session.seeded_from_incarnation_seq,
        seeded_up_to: session.seeded_up_to_turn_seq,
        target_incarnation: nil
      }
    end
  end

  defp incoming_target_incarnation(%{"turns" => [%{"incarnation_seq" => inc} | _]}) when is_integer(inc), do: inc
  defp incoming_target_incarnation(_), do: 1

  defp translate_source_incarnation(_source_id, nil, _seeded_up_to), do: nil

  # Resolve a source incarnation strictly from verified Control evidence:
  # 1. Exact mapping in `collected_session_incarnations` for `(source_id, source_inc)`
  #    verified to hold turns on the source session (respecting `seeded_up_to` if present).
  # 2. Otherwise leave unresolved (`nil`) instead of guessing a raw unmapped integer
  #    that may belong to a different source incarnation or never existed.
  defp translate_source_incarnation(source_id, source_inc, seeded_up_to) when is_integer(source_inc) do
    source_uuid = SymmetryControl.UUID.dump(source_id)

    case Repo.query!(
           """
           SELECT control_incarnation_seq
           FROM collected_session_incarnations
           WHERE session_id = $1::uuid AND source_incarnation_seq = $2
           """,
           [source_uuid, source_inc]
         ) do
      %{rows: [[ctrl_inc]]} ->
        if source_incarnation_exists?(source_uuid, ctrl_inc, seeded_up_to), do: ctrl_inc

      %{rows: []} ->
        nil
    end
  end

  defp translate_source_incarnation(_source_id, _other, _seeded_up_to), do: nil

  defp source_incarnation_exists?(source_uuid, ctrl_inc, seeded_up_to) do
    if is_integer(seeded_up_to) and seeded_up_to >= 1 do
      case Repo.query!(
             """
             SELECT 1
             FROM collected_turns
             WHERE session_id = $1::uuid
               AND incarnation_seq = $2
               AND turn_seq <= $3
             LIMIT 1
             """,
             [source_uuid, ctrl_inc, seeded_up_to]
           ) do
        %{rows: [[1]]} -> true
        _ -> false
      end
    else
      case Repo.query!(
             """
             SELECT 1
             FROM collected_turns
             WHERE session_id = $1::uuid AND incarnation_seq = $2
             LIMIT 1
             """,
             [source_uuid, ctrl_inc]
           ) do
        %{rows: [[1]]} -> true
        _ -> false
      end
    end
  end

  defp load_incarnation_map(session_id) do
    %{rows: rows} =
      Repo.query!(
        """
        SELECT source_incarnation_seq, control_incarnation_seq
        FROM collected_session_incarnations
        WHERE session_id = $1::uuid
        """,
        [SymmetryControl.UUID.dump(session_id)]
      )

    Map.new(rows, fn [src, ctrl] -> {src, ctrl} end)
  end

  defp persist_incarnation_map!(session_id, before_map, after_map) do
    Enum.each(after_map, fn {src, ctrl} ->
      if Map.get(before_map, src) != ctrl do
        Repo.query!(
          """
          INSERT INTO collected_session_incarnations (session_id, source_incarnation_seq, control_incarnation_seq, updated_at)
          VALUES ($1::uuid, $2, $3, now())
          ON CONFLICT (session_id, source_incarnation_seq) DO UPDATE
            SET control_incarnation_seq = EXCLUDED.control_incarnation_seq,
                updated_at = now()
          """,
          [SymmetryControl.UUID.dump(session_id), src, ctrl]
        )
      end
    end)
  end

  defp ingest_turns!(session, incoming, inc_map, seed_info) do
    max_mapped_inc = inc_map |> Map.values() |> Enum.max(fn -> 0 end)
    # High-water mark of ALL Control incarnations ever allocated on this session.
    # When `inc_map` is empty (brand-new session with no committed turns yet),
    # allow the first source incarnation to keep its own coordinate (e.g. 1).
    # Once ANY Control incarnation has been allocated, unmapped source incarnations
    # MUST allocate strictly above the high-water mark so retired Control
    # incarnations (which still hold immutable historical turns) are NEVER reused.
    high_water =
      if inc_map == %{} and session.turn_count == 0 and session.max_committed_turn_seq == 0 do
        0
      else
        max(session.current_incarnation_seq, max_mapped_inc)
      end

    grouped_sources =
      incoming
      |> Enum.map(&validate_pg_int!(&1["incarnation_seq"]))
      |> Enum.uniq()

    used_control_incs = inc_map |> Map.values() |> MapSet.new()

    # Assign a monotonic, non-reusing candidate Control incarnation for each incoming source incarnation.
    {candidate_map, used_after_candidates, max_after_candidates} =
      Enum.reduce(grouped_sources, {inc_map, used_control_incs, high_water}, fn src_inc, {map_acc, used_acc, max_acc} ->
        case Map.fetch(map_acc, src_inc) do
          {:ok, existing_ctrl} ->
            {map_acc, MapSet.put(used_acc, existing_ctrl), max(max_acc, existing_ctrl)}

          :error ->
            if src_inc > max_acc and not MapSet.member?(used_acc, src_inc) do
              {Map.put(map_acc, src_inc, src_inc), MapSet.put(used_acc, src_inc), src_inc}
            else
              allocated = next_pg_incarnation!(max_acc)
              {Map.put(map_acc, src_inc, allocated), MapSet.put(used_acc, allocated), allocated}
            end
        end
      end)

    # Query ONLY the candidate (incarnation_seq, turn_seq) coordinates instead of
    # materializing the entire session history under the session write lock.
    candidate_coords =
      incoming
      |> Enum.map(fn turn ->
        src_inc = validate_pg_int!(turn["incarnation_seq"])
        turn_seq = validate_pg_int!(turn["turn_seq"])
        {Map.fetch!(candidate_map, src_inc), turn_seq}
      end)
      |> Enum.uniq()

    existing = existing_turns_for_coordinates(session.id, candidate_coords)

    # Group conflicts per incoming source_incarnation_seq so all turns in a rewritten
    # batch move coherently to one fresh unused Control incarnation.
    {effective_map, next_max} =
      grouped_sources
      |> Enum.reduce({candidate_map, used_after_candidates, max_after_candidates}, fn src_inc,
                                                                                      {map_acc, used_acc, max_acc} ->
        mapped_inc = Map.fetch!(map_acc, src_inc)

        turns_for_src =
          Enum.filter(incoming, fn turn -> turn["incarnation_seq"] == src_inc end)

        has_conflict? =
          Enum.any?(turns_for_src, fn turn ->
            seq = validate_pg_int!(turn["turn_seq"])
            digest = decode_digest!(turn["content_sha256"])

            case Map.get(existing, {mapped_inc, seq}) do
              nil -> false
              %{content_sha256: stored_digest} -> stored_digest != digest
            end
          end)

        if has_conflict? do
          bumped = next_pg_incarnation!(max_acc)
          {Map.put(map_acc, src_inc, bumped), MapSet.put(used_acc, bumped), bumped}
        else
          {map_acc, used_acc, max(max_acc, mapped_inc)}
        end
      end)
      |> then(fn {map_acc, _used_acc, max_acc} -> {map_acc, max_acc} end)

    {inserted, _seen, final_max} =
      Enum.reduce(incoming, {[], existing, next_max}, fn turn, {acc, seen_acc, max_acc} ->
        src_inc = validate_pg_int!(turn["incarnation_seq"])
        turn_seq = validate_pg_int!(turn["turn_seq"])
        target_inc = Map.fetch!(effective_map, src_inc)
        digest = decode_digest!(turn["content_sha256"])

        case Map.get(seen_acc, {target_inc, turn_seq}) do
          %{content_sha256: ^digest} = row ->
            {[{row, turn, true} | acc], seen_acc, max(max_acc, row.incarnation_seq)}

          nil ->
            row = insert_turn!(session, turn, target_inc, seed_info)

            entry = %{
              id: row.id,
              incarnation_seq: row.incarnation_seq,
              turn_seq: row.turn_seq,
              content_sha256: row.content_sha256,
              is_imported_seed: row.is_imported_seed
            }

            {[{row, turn, false} | acc], Map.put(seen_acc, {target_inc, turn_seq}, entry),
             max(max_acc, row.incarnation_seq)}

          %{} ->
            # Defensive: duplicate conflicting turn_seq within the exact same request
            Repo.rollback(:invalid_turn)
        end
      end)

    {Enum.reverse(inserted), effective_map, final_max}
  end

  defp next_pg_incarnation!(current) when is_integer(current) and current < @max_pg_int, do: current + 1
  defp next_pg_incarnation!(_current), do: Repo.rollback(:incarnation_overflow)

  defp existing_turns_for_coordinates(_session_id, []), do: %{}

  defp existing_turns_for_coordinates(session_id, coords) do
    incs = Enum.map(coords, &elem(&1, 0))
    seqs = Enum.map(coords, &elem(&1, 1))

    %{rows: rows} =
      Repo.query!(
        """
        SELECT t.id::text, t.incarnation_seq, t.turn_seq, t.content_sha256, t.is_imported_seed
        FROM collected_turns t
        JOIN unnest($2::int4[], $3::int4[]) AS c(inc_seq, t_seq)
          ON t.incarnation_seq = c.inc_seq AND t.turn_seq = c.t_seq
        WHERE t.session_id = $1::uuid
        """,
        [SymmetryControl.UUID.dump(session_id), incs, seqs]
      )

    Map.new(rows, fn [id, inc_seq, turn_seq, digest, is_seed] ->
      {{inc_seq, turn_seq},
       %{
         id: id,
         incarnation_seq: inc_seq,
         turn_seq: turn_seq,
         content_sha256: digest,
         is_imported_seed: is_seed
       }}
    end)
  end

  defp insert_turn!(session, turn, incarnation, seed_info) do
    turn_seq = validate_pg_int!(turn["turn_seq"])
    content = turn["content_text"] || ""
    files = normalize_files(turn["files_touched"] || [])
    imported = imported_seed?(turn, incarnation, turn_seq, seed_info)

    attrs = %{
      session_id: session.id,
      incarnation_seq: incarnation,
      turn_seq: turn_seq,
      native_entry_id: turn["native_entry_id"],
      parent_entry_id: turn["parent_entry_id"],
      is_imported_seed: imported,
      role: turn["role"],
      model: turn["model"],
      tool_name: turn["tool_name"],
      files_touched: files,
      files_touched_text: files_text(files),
      content_text: content,
      content_sha256: decode_digest!(turn["content_sha256"]),
      structured_payload: turn["structured_payload"],
      content_truncated: turn["content_truncated"] == true,
      omitted_bytes: turn["omitted_bytes"] || 0,
      occurred_at: parse_time!(turn["occurred_at"] || session.started_at)
    }

    changeset = CollectedTurn.changeset(%CollectedTurn{id: UUID.generate()}, attrs)

    case Repo.insert(changeset) do
      {:ok, row} -> row
      {:error, changeset} -> Repo.rollback({:invalid_turn, changeset.errors})
    end
  end

  defp imported_seed?(turn, incarnation, turn_seq, seed_info) do
    cond do
      is_boolean(turn["is_imported_seed"]) ->
        turn["is_imported_seed"]

      not is_nil(seed_info.source_id) and is_integer(seed_info.seeded_up_to) and
        incarnation == (seed_info.target_incarnation || 1) and turn_seq <= seed_info.seeded_up_to ->
        true

      true ->
        false
    end
  end

  defp update_session_aggregates!(session, new_rows, effective_incarnation, outcome) do
    non_seed_rows = Enum.reject(new_rows, fn {row, _turn, _replayed} -> row.is_imported_seed end)

    max_seq =
      new_rows
      |> Enum.map(fn {row, _turn, _replayed} -> row.turn_seq end)
      |> Enum.max(fn -> 0 end)

    input_tokens = Enum.reduce(non_seed_rows, 0, fn {_row, turn, _}, acc -> acc + (turn["input_tokens"] || 0) end)
    output_tokens = Enum.reduce(non_seed_rows, 0, fn {_row, turn, _}, acc -> acc + (turn["output_tokens"] || 0) end)
    cost_microusd = Enum.reduce(non_seed_rows, 0, fn {_row, turn, _}, acc -> acc + (turn["cost_microusd"] || 0) end)

    updates = [
      turn_count: session.turn_count + length(non_seed_rows),
      max_committed_turn_seq: max(session.max_committed_turn_seq, max_seq),
      current_incarnation_seq: max(session.current_incarnation_seq, effective_incarnation),
      total_input_tokens: session.total_input_tokens + input_tokens,
      total_output_tokens: session.total_output_tokens + output_tokens,
      cost_microusd: session.cost_microusd + cost_microusd
    ]

    updates =
      if outcome != nil and should_update_outcome?(session.outcome, outcome) do
        [{:outcome, outcome} | updates]
      else
        updates
      end

    updates =
      if non_seed_rows == [] do
        updates
      else
        [{:is_quarantined, false} | updates]
      end

    Repo.update_all(from(s in CollectedSession, where: s.id == ^session.id), set: updates)
  end

  defp should_update_outcome?(existing, incoming) do
    if existing in @terminal_outcomes and incoming not in @terminal_outcomes do
      false
    else
      true
    end
  end

  defp maybe_segment!(_session, nil, _inserted), do: :ok

  defp maybe_segment!(session, %{run_id: run_id}, inserted) do
    inserted
    |> Enum.group_by(fn {row, _turn, _replayed} -> row.incarnation_seq end)
    |> Enum.each(fn {incarnation_seq, rows} ->
      seqs = Enum.map(rows, fn {row, _turn, _replayed} -> row.turn_seq end)
      from_seq = Enum.min(seqs, fn -> 0 end)
      to_seq = Enum.max(seqs, fn -> 0 end)

      if from_seq > 0 do
        Repo.query!(
          """
          INSERT INTO run_session_segments (run_id, session_id, incarnation_seq, from_turn_seq, to_turn_seq)
          VALUES ($1::uuid, $2::uuid, $3, $4, $5)
          ON CONFLICT (run_id, session_id, incarnation_seq) DO UPDATE
            SET from_turn_seq = LEAST(run_session_segments.from_turn_seq, EXCLUDED.from_turn_seq),
                to_turn_seq = GREATEST(run_session_segments.to_turn_seq, EXCLUDED.to_turn_seq)
          """,
          [SymmetryControl.UUID.dump(run_id), SymmetryControl.UUID.dump(session.id), incarnation_seq, from_seq, to_seq]
        )
      end
    end)
  end

  defp resolve_or_insert_session_ids!(credential, origin_kind, prepared, run_infos_by_idx) do
    unique_entries =
      Enum.uniq_by(prepared, fn e -> {e.session["harness_kind"], e.session["native_session_id"]} end)

    existing = lookup_session_ids(credential.instance_id, unique_entries)

    missing =
      unique_entries
      |> Enum.reject(fn e -> Map.has_key?(existing, {e.session["harness_kind"], e.session["native_session_id"]}) end)
      |> Enum.sort_by(fn e -> {e.session["harness_kind"] || "", e.session["native_session_id"] || ""} end)

    if missing == [] do
      existing
    else
      Enum.each(missing, fn entry ->
        run_info = Map.fetch!(run_infos_by_idx, entry.idx)
        outcome = derive_outcome(entry.session, run_info)

        Repo.query!(
          """
          INSERT INTO collected_sessions
            (id, instance_id, user_id, origin_kind, project_id, repository_id, harness_kind,
             native_session_id, current_incarnation_seq, origin, git_branch, head_oid, outcome,
             started_at, last_activity_at)
          VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5::uuid, $6::uuid, $7, $8, 1, $9, $10, $11, $12, $13, $14)
          ON CONFLICT (instance_id, harness_kind, native_session_id) DO NOTHING
          """,
          [
            SymmetryControl.UUID.dump(Ecto.UUID.generate()),
            SymmetryControl.UUID.dump(credential.instance_id),
            SymmetryControl.UUID.dump(credential.user_id),
            origin_kind,
            SymmetryControl.UUID.dump(entry.project_ctx.project_id),
            SymmetryControl.UUID.dump(entry.project_ctx.repository_id),
            entry.session["harness_kind"],
            entry.session["native_session_id"],
            entry.session["origin"],
            entry.session["git_branch"],
            entry.session["head_oid"],
            outcome,
            entry.started_at,
            entry.last_activity_at
          ]
        )
      end)

      lookup_session_ids(credential.instance_id, unique_entries)
    end
  end

  defp lookup_session_ids(_instance_id, []), do: %{}

  defp lookup_session_ids(instance_id, entries) do
    harnesses = Enum.map(entries, & &1.session["harness_kind"])
    natives = Enum.map(entries, & &1.session["native_session_id"])

    %{rows: rows} =
      Repo.query!(
        """
        SELECT s.harness_kind, s.native_session_id, s.id::text
        FROM collected_sessions s
        JOIN unnest($2::text[], $3::text[]) AS q(hk, nid)
          ON s.harness_kind = q.hk AND s.native_session_id = q.nid
        WHERE s.instance_id = $1::uuid
        """,
        [SymmetryControl.UUID.dump(instance_id), harnesses, natives]
      )

    Map.new(rows, fn [hk, nid, id] -> {{hk, nid}, id} end)
  end

  defp update_locked_session_metadata!(locked, entry) do
    next_last =
      if is_nil(locked.last_activity_at) or DateTime.after?(entry.last_activity_at, locked.last_activity_at),
        do: entry.last_activity_at,
        else: locked.last_activity_at

    next_branch = entry.session["git_branch"] || locked.git_branch
    next_head = entry.session["head_oid"] || locked.head_oid
    # Preserve existing non-null repository affinity (never reattribute a session
    # to a different repository within the same project).
    next_repo = locked.repository_id || entry.project_ctx.repository_id

    if next_last != locked.last_activity_at or next_branch != locked.git_branch or next_head != locked.head_oid or
         next_repo != locked.repository_id do
      Repo.update_all(
        from(s in CollectedSession, where: s.id == ^locked.id),
        set: [
          last_activity_at: next_last,
          git_branch: next_branch,
          head_oid: next_head,
          repository_id: next_repo
        ]
      )

      %{locked | last_activity_at: next_last, git_branch: next_branch, head_oid: next_head, repository_id: next_repo}
    else
      locked
    end
  end

  defp validate_pg_int!(value) when is_integer(value) and value >= 1 and value <= @max_pg_int, do: value
  defp validate_pg_int!(_), do: Repo.rollback(:invalid_turn)

  defp cast_uuid!(value, error_reason) when is_binary(value) do
    case Ecto.UUID.dump(value) do
      {:ok, dumped} -> dumped
      :error -> Repo.rollback(error_reason)
    end
  end

  defp cast_uuid!(_value, error_reason), do: Repo.rollback(error_reason)

  defp parse_time!(%DateTime{} = value), do: DateTime.truncate(value, :microsecond)

  defp parse_time!(value) when is_binary(value) do
    case DateTime.from_iso8601(value) do
      {:ok, datetime, _offset} -> DateTime.truncate(datetime, :microsecond)
      _ -> Repo.rollback(:invalid_timestamp)
    end
  end

  defp parse_time!(_value), do: Repo.rollback(:invalid_timestamp)

  defp decode_digest!(value) when is_binary(value) do
    case Base.decode16(value, case: :mixed) do
      {:ok, <<_::binary-size(32)>> = digest} -> digest
      _ -> Repo.rollback(:invalid_digest)
    end
  end

  defp decode_digest!(_value), do: Repo.rollback(:invalid_digest)

  defp normalize_files(files) do
    files
    |> Enum.filter(&is_binary/1)
    |> Enum.map(&Bounds.trim_utf8(&1, @max_path_bytes))
    |> Enum.reject(&(&1 == ""))
    |> Enum.uniq()
    |> Enum.take(@max_files)
  end

  defp files_text(files) do
    files
    |> Enum.flat_map(fn path -> [path | String.split(path, ["/", "\\", "."], trim: true)] end)
    |> Enum.uniq()
    |> Enum.join(" ")
    |> Bounds.trim_utf8(@max_files_text_bytes)
  end
end
