defmodule SymmetryControl.Archive.Ingest do
  @moduledoc """
  Server-authoritative archive ingest.

  `POST /api/v2/archive/ingest` authenticates an enrolled instance and derives
  `(instance_id, user_id, origin_kind)` from the durable instance row. The wire
  never carries a user identity. Turns are immutable: a replayed coordinate
  with the same `content_sha256` returns the existing `turn_id`; a differing
  digest opens a new source incarnation with fresh turn ids instead of
  overwriting cited text.
  """

  import Ecto.Query

  alias SymmetryControl.Archive.CollectedSession
  alias SymmetryControl.Archive.CollectedTurn
  alias SymmetryControl.Archive.Scope
  alias SymmetryControl.Repo

  @max_files 128
  @max_path_bytes 512
  @max_files_text_bytes 4096

  @type result ::
          {:ok, map()}
          | {:error, :instance_mismatch | :project_unresolved | :invalid_timestamp | :invalid_digest | :not_instance}

  @spec ingest(term(), map()) :: result()
  def ingest(credential, %{"instance_id" => instance_id, "sessions" => sessions} = body) when is_list(sessions) do
    with :ok <- authorize(credential, instance_id),
         {:ok, team_id} <- Scope.team_id(credential) do
      origin_kind = origin_kind(credential)

      fn ->
        results =
          Enum.map(sessions, fn session ->
            ingest_session!(credential, team_id, origin_kind, session)
          end)

        response = %{
          "schema_version" => "symmetry.v2.archive_ingest_response",
          "replayed" => Enum.all?(results, & &1.replayed),
          "sessions" => Enum.map(results, & &1.response)
        }

        if is_binary(body["batch_id"]) do
          Map.put(response, "batch_id", body["batch_id"])
        else
          response
        end
      end
      |> Repo.transaction()
      |> unwrap_transaction()
    end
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

  defp normalize_error({:invalid_turn, _errors}), do: :invalid_turn
  defp normalize_error(reason) when is_atom(reason), do: reason
  defp normalize_error(_other), do: :invalid_turn

  defp ingest_session!(credential, team_id, origin_kind, session) do
    harness = session["harness_kind"]
    native_id = session["native_session_id"]
    repository_slug = session["repository_slug"]

    project_ctx =
      case Scope.resolve_project(team_id, nil, repository_slug) do
        {:ok, ctx} -> ctx
        {:error, _} -> Repo.rollback(:project_unresolved)
      end

    started_at = parse_time!(session["started_at"])
    last_activity_at = parse_time!(session["last_activity_at"])

    session_row =
      upsert_session!(%{
        instance_id: credential.instance_id,
        user_id: credential.user_id,
        origin_kind: origin_kind,
        project_id: project_ctx.project_id,
        repository_id: project_ctx.repository_id,
        harness_kind: harness,
        native_session_id: native_id,
        origin: session["origin"],
        git_branch: session["git_branch"],
        head_oid: session["head_oid"],
        started_at: started_at,
        last_activity_at: last_activity_at
      })

    locked = lock_session!(session_row.id)

    {seeded_from_id, seeded_incarnation, seeded_up_to} =
      resolve_seed!(locked, session)

    incoming = session["turns"] || []
    {existing, by_seq} = existing_turns(locked.id, incoming)
    bump_incarnation = conflict?(existing, by_seq, incoming)
    target_incarnation = if bump_incarnation, do: locked.current_incarnation_seq + 1, else: locked.current_incarnation_seq

    inserted =
      Enum.map(incoming, fn turn ->
        coordinate = {turn["incarnation_seq"], turn["turn_seq"]}
        digest = decode_digest!(turn["content_sha256"])

        case replay_row(Map.get(existing, coordinate), Map.get(by_seq, turn["turn_seq"]), digest) do
          %CollectedTurn{} = row ->
            {row, true}

          nil ->
            {insert_turn!(
               locked,
               turn,
               target_incarnation,
               bump_incarnation,
               seeded_from_id,
               seeded_incarnation,
               seeded_up_to
             ), false}
        end
      end)

    new_rows = Enum.reject(inserted, fn {_row, replayed} -> replayed end)
    update_session_aggregates!(locked, inserted, target_incarnation)
    maybe_segment!(locked, session, inserted, target_incarnation)

    response = %{
      "session_id" => locked.id,
      "incarnation_seq" => max(target_incarnation, locked.current_incarnation_seq),
      "turns" =>
        Enum.map(inserted, fn {row, replayed} ->
          %{
            "turn_id" => row.id,
            "incarnation_seq" => row.incarnation_seq,
            "turn_seq" => row.turn_seq,
            "replayed" => replayed
          }
        end)
    }

    %{response: response, replayed: new_rows == []}
  end

  defp resolve_seed!(session, incoming_session) do
    native_source = incoming_session["seeded_from_session_id"]

    if is_binary(native_source) and native_source != "" do
      case Repo.one(
             from s in CollectedSession,
               where:
                 s.instance_id == ^session.instance_id and s.harness_kind == ^session.harness_kind and
                   s.native_session_id == ^native_source,
               select: s.id
           ) do
        nil ->
          {nil, nil, nil}

        source_id ->
          Repo.update_all(
            from(s in CollectedSession, where: s.id == ^session.id),
            set: [
              seeded_from_session_id: source_id,
              seeded_from_incarnation_seq: incoming_session["seeded_from_incarnation_seq"],
              seeded_up_to_turn_seq: incoming_session["seeded_up_to_turn_seq"]
            ]
          )

          {source_id, incoming_session["seeded_from_incarnation_seq"], incoming_session["seeded_up_to_turn_seq"]}
      end
    else
      {session.seeded_from_session_id, session.seeded_from_incarnation_seq, session.seeded_up_to_turn_seq}
    end
  end

  defp conflict?(existing, by_seq, incoming) do
    Enum.any?(incoming, fn turn ->
      digest = decode_digest!(turn["content_sha256"])

      case Map.get(existing, {turn["incarnation_seq"], turn["turn_seq"]}) do
        nil ->
          false

        row ->
          row.content_sha256 != digest and replay_row(nil, Map.get(by_seq, turn["turn_seq"]), digest) == nil
      end
    end)
  end

  defp replay_row(%CollectedTurn{} = row, siblings, digest) do
    if row.content_sha256 == digest, do: row, else: replay_row(nil, siblings, digest)
  end

  defp replay_row(nil, siblings, digest) do
    Enum.find(siblings || [], fn row -> row.content_sha256 == digest end)
  end

  defp existing_turns(session_id, incoming) do
    turn_seqs = incoming |> Enum.map(& &1["turn_seq"]) |> Enum.reject(&is_nil/1) |> Enum.uniq()

    if turn_seqs == [] do
      {%{}, %{}}
    else
      rows =
        Repo.all(
          from t in CollectedTurn,
            where: t.session_id == ^session_id and t.turn_seq in ^turn_seqs,
            select: t
        )

      by_coordinate = Map.new(rows, fn row -> {{row.incarnation_seq, row.turn_seq}, row} end)
      by_seq = Enum.group_by(rows, & &1.turn_seq)
      {by_coordinate, by_seq}
    end
  end

  defp insert_turn!(session, turn, fallback_incarnation, bump?, seeded_from_id, seeded_incarnation, seeded_up_to) do
    incarnation =
      cond do
        bump? -> fallback_incarnation
        is_integer(turn["incarnation_seq"]) and turn["incarnation_seq"] > 0 -> turn["incarnation_seq"]
        true -> fallback_incarnation
      end

    turn_seq = turn["turn_seq"]
    content = turn["content_text"] || ""
    files = normalize_files(turn["files_touched"] || [])
    imported = imported_seed?(turn, turn_seq, seeded_from_id, seeded_incarnation, seeded_up_to)

    attrs = %{
      session_id: session.id,
      incarnation_seq: incarnation,
      turn_seq: turn_seq,
      native_entry_id: turn["native_entry_id"],
      is_imported_seed: imported,
      role: turn["role"],
      tool_name: turn["tool_name"],
      files_touched: files,
      files_touched_text: files_text(files),
      content_text: content,
      content_sha256: decode_digest!(turn["content_sha256"]),
      occurred_at: parse_time!(turn["occurred_at"] || session.started_at)
    }

    changeset = CollectedTurn.changeset(%CollectedTurn{id: SymmetryControl.Archive.UUID.generate()}, attrs)

    case Repo.insert(changeset,
           on_conflict: :nothing,
           conflict_target: [:session_id, :incarnation_seq, :turn_seq]
         ) do
      {:ok, %CollectedTurn{id: nil}} ->
        Repo.one!(
          from t in CollectedTurn,
            where: t.session_id == ^session.id and t.incarnation_seq == ^incarnation and t.turn_seq == ^turn_seq
        )

      {:ok, row} ->
        row

      {:error, changeset} ->
        Repo.rollback({:invalid_turn, changeset.errors})
    end
  end

  defp imported_seed?(turn, turn_seq, seeded_from_id, _seeded_incarnation, seeded_up_to) do
    turn["is_imported_seed"] == true or
      (not is_nil(seeded_from_id) and is_integer(seeded_up_to) and is_integer(turn_seq) and turn_seq <= seeded_up_to)
  end

  defp update_session_aggregates!(session, inserted, target_incarnation) do
    new_rows = Enum.reject(inserted, fn {_row, replayed} -> replayed end)
    max_seq = new_rows |> Enum.map(fn {row, _} -> row.turn_seq end) |> Enum.max(fn -> 0 end)

    updates = [
      turn_count: session.turn_count + length(new_rows),
      max_committed_turn_seq: max(session.max_committed_turn_seq, max_seq),
      current_incarnation_seq: max(session.current_incarnation_seq, target_incarnation)
    ]

    updates =
      if new_rows == [] do
        updates
      else
        [{:is_quarantined, false} | updates]
      end

    Repo.update_all(from(s in CollectedSession, where: s.id == ^session.id), set: updates)
  end

  defp maybe_segment!(session, incoming_session, inserted, incarnation_seq) do
    run_id = incoming_session["run_id"]

    if is_binary(run_id) and run_id != "" and session.origin == "symmetry_run" do
      if Repo.one(
           from r in "runs",
             where: r.id == type(^run_id, :binary_id) and r.instance_id == ^session.instance_id,
             select: r.id
         ) do
        seqs = Enum.map(inserted, fn {row, _} -> row.turn_seq end)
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
            [dump_uuid(run_id), dump_uuid(session.id), incarnation_seq, from_seq, to_seq]
          )
        end
      end
    end
  end

  defp upsert_session!(attrs) do
    """
    INSERT INTO collected_sessions
      (id, instance_id, user_id, origin_kind, project_id, repository_id, harness_kind,
       native_session_id, current_incarnation_seq, origin, git_branch, head_oid,
       started_at, last_activity_at)
    VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5::uuid, $6::uuid, $7, $8, 1, $9, $10, $11, $12, $13)
    ON CONFLICT (instance_id, harness_kind, native_session_id) DO UPDATE SET
      last_activity_at = GREATEST(collected_sessions.last_activity_at, EXCLUDED.last_activity_at),
      git_branch = COALESCE(EXCLUDED.git_branch, collected_sessions.git_branch),
      head_oid = COALESCE(EXCLUDED.head_oid, collected_sessions.head_oid),
      repository_id = COALESCE(EXCLUDED.repository_id, collected_sessions.repository_id),
      project_id = CASE WHEN EXCLUDED.project_id IS NULL THEN collected_sessions.project_id ELSE EXCLUDED.project_id END
    RETURNING id::text, current_incarnation_seq, turn_count, max_committed_turn_seq,
              seeded_from_session_id::text, seeded_from_incarnation_seq, seeded_up_to_turn_seq,
              origin, instance_id::text
    """
    |> Repo.query!([
      dump_uuid(Ecto.UUID.generate()),
      dump_uuid(attrs.instance_id),
      dump_uuid(attrs.user_id),
      attrs.origin_kind,
      dump_uuid(attrs.project_id),
      dump_uuid(attrs.repository_id),
      attrs.harness_kind,
      attrs.native_session_id,
      attrs.origin,
      attrs.git_branch,
      attrs.head_oid,
      attrs.started_at,
      attrs.last_activity_at
    ])
    |> then(fn %{rows: [row]} -> session_from_row(row) end)
  end

  defp session_from_row([id, incarnation, turn_count, max_seq, seeded_id, seeded_inc, seeded_up, origin, instance_id]) do
    %CollectedSession{
      id: id,
      current_incarnation_seq: incarnation,
      turn_count: turn_count,
      max_committed_turn_seq: max_seq,
      seeded_from_session_id: seeded_id,
      seeded_from_incarnation_seq: seeded_inc,
      seeded_up_to_turn_seq: seeded_up,
      origin: origin,
      instance_id: instance_id
    }
  end

  defp lock_session!(id) do
    Repo.one!(from s in CollectedSession, where: s.id == ^id, lock: "FOR UPDATE")
  end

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
    |> Enum.map(&trim_utf8(&1, @max_path_bytes))
    |> Enum.reject(&(&1 == ""))
    |> Enum.uniq()
    |> Enum.take(@max_files)
  end

  defp files_text(files) do
    files
    |> Enum.flat_map(fn path -> [path | String.split(path, ["/", "\\", "."], trim: true)] end)
    |> Enum.uniq()
    |> Enum.join(" ")
    |> trim_utf8(@max_files_text_bytes)
  end

  defp dump_uuid(<<_::128>> = value), do: value
  defp dump_uuid(value) when is_binary(value), do: Ecto.UUID.dump!(value)

  defp trim_utf8(value, max) when byte_size(value) <= max, do: value

  defp trim_utf8(value, max) do
    cut = boundary(value, max)
    binary_part(value, 0, cut)
  end

  defp boundary(_value, 0), do: 0

  defp boundary(value, cut) do
    if cut < byte_size(value) and not utf8_boundary?(value, cut) do
      boundary(value, cut - 1)
    else
      cut
    end
  end

  defp utf8_boundary?(value, cut) do
    case :binary.at(value, cut) do
      byte when byte in 0x80..0xBF -> false
      _ -> true
    end
  end
end
