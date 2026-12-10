defmodule SymmetryControl.Archive.Dreaming.Lifecycle do
  @moduledoc """
  Human review lifecycle for Dream proposals.

  Dream output never silently overwrites human-verified or pinned notes; the
  reviewer can approve a proposal (promoting it to the current revision),
  reject it (marking its `disposition = "rejected"` so it can never be approved
  or surfaced in recall), supersede a note, or author a human revision.
  """

  import Ecto.Query

  alias SymmetryControl.Archive.Bounds
  alias SymmetryControl.Archive.Dreaming
  alias SymmetryControl.Archive.MemoryCitation
  alias SymmetryControl.Archive.MemoryNote
  alias SymmetryControl.Archive.MemoryRevision
  alias SymmetryControl.Archive.MemoryRevisionInput
  alias SymmetryControl.Archive.Scope
  alias SymmetryControl.Archive.UUID
  alias SymmetryControl.Repo

  @spec approve(term(), binary(), map()) :: {:ok, map()} | {:error, atom()}
  def approve(credential, revision_id, attrs \\ %{}) do
    with {:ok, project_ids} <- scope(credential) do
      fn ->
        # Always lock in deterministic order: MemoryNote -> MemoryRevision
        # so concurrent review and edit transactions never deadlock.
        {note, revision} = lock_note_then_revision!(revision_id)
        verify_project!(note.project_id, project_ids)
        verify_expected_note_version!(note, attrs)
        verify_expected_disposition!(revision, attrs)

        cond do
          revision.is_quarantined ->
            Repo.rollback(:revision_quarantined)

          revision.disposition == "rejected" ->
            Repo.rollback(:revision_rejected)

          revision.disposition == "superseded" ->
            Repo.rollback(:revision_superseded)

          true ->
            :ok
        end

        if not is_nil(note.current_revision_id) and note.current_revision_id != revision.id do
          Repo.update_all(
            from(r in MemoryRevision,
              where: r.id == ^note.current_revision_id and r.disposition != "rejected"
            ),
            set: [disposition: "superseded"]
          )
        end

        Repo.update_all(from(r in MemoryRevision, where: r.id == ^revision.id),
          set: [human_verified: true, disposition: "approved"]
        )

        Repo.update_all(from(n in MemoryNote, where: n.id == ^note.id),
          set: [
            current_revision_id: revision.id,
            state: "active",
            lock_version: note.lock_version + 1,
            updated_at: Dreaming.now()
          ]
        )

        %{
          "note_id" => note.id,
          "revision_id" => revision.id,
          "disposition" => "approved",
          "state" => "active",
          "lock_version" => note.lock_version + 1
        }
      end
      |> Repo.transaction()
      |> unwrap()
    end
  end

  @spec reject(term(), binary(), map()) :: {:ok, map()} | {:error, atom()}
  def reject(credential, revision_id, attrs \\ %{}) do
    with {:ok, project_ids} <- scope(credential) do
      fn ->
        {note, revision} = lock_note_then_revision!(revision_id)
        verify_project!(note.project_id, project_ids)
        verify_expected_note_version!(note, attrs)
        verify_expected_disposition!(revision, attrs)

        Repo.update_all(from(r in MemoryRevision, where: r.id == ^revision.id),
          set: [disposition: "rejected", human_verified: false]
        )

        state =
          cond do
            note.current_revision_id == revision.id ->
              "archived"

            note.state == "proposed_conflict" and not has_pending_proposals?(note.id, note.current_revision_id) ->
              if is_nil(note.current_revision_id), do: "archived", else: "active"

            true ->
              note.state
          end

        Repo.update_all(from(n in MemoryNote, where: n.id == ^note.id),
          set: [state: state, lock_version: note.lock_version + 1, updated_at: Dreaming.now()]
        )

        %{
          "note_id" => note.id,
          "revision_id" => revision.id,
          "disposition" => "rejected",
          "state" => state,
          "lock_version" => note.lock_version + 1
        }
      end
      |> Repo.transaction()
      |> unwrap()
    end
  end

  @spec supersede(term(), binary(), binary(), map()) :: {:ok, map()} | {:error, atom()}
  def supersede(credential, note_id, by_note_id, attrs \\ %{}) do
    with {:ok, project_ids} <- scope(credential) do
      fn ->
        # Lock both notes in ascending UUID order to avoid supersede deadlocks.
        {note_uuid, replacement_uuid} = {cast_uuid!(note_id), cast_uuid!(by_note_id)}

        {note, replacement} =
          if note_uuid <= replacement_uuid do
            {fetch_note!(note_uuid), fetch_note!(replacement_uuid)}
          else
            rep = fetch_note!(replacement_uuid)
            n = fetch_note!(note_uuid)
            {n, rep}
          end

        verify_project!(note.project_id, project_ids)
        verify_expected_note_version!(note, attrs)

        if replacement.project_id != note.project_id do
          Repo.rollback(:cross_project)
        end

        Repo.update_all(from(n in MemoryNote, where: n.id == ^note.id),
          set: [
            state: "superseded",
            superseded_by_note_id: replacement.id,
            lock_version: note.lock_version + 1,
            updated_at: Dreaming.now()
          ]
        )

        %{
          "note_id" => note.id,
          "superseded_by_note_id" => replacement.id,
          "lock_version" => note.lock_version + 1
        }
      end
      |> Repo.transaction()
      |> unwrap()
    end
  end

  @spec edit(term(), binary(), map()) :: {:ok, map()} | {:error, atom()}
  def edit(credential, note_id, attrs) do
    with {:ok, project_ids} <- scope(credential),
         {:ok, title} <- validate_edit_text(Map.get(attrs, "title")),
         {:ok, summary_line} <- validate_edit_text(Map.get(attrs, "summary_line")),
         {:ok, body_markdown} <- validate_edit_text(Map.get(attrs, "body_markdown")) do
      fn ->
        note_uuid = cast_uuid!(note_id)
        prelocked_turns = prelock_inherited_turns!(note_uuid, attrs)
        note = fetch_note!(note_uuid)
        verify_project!(note.project_id, project_ids)
        verify_expected_note_version!(note, attrs)

        base_rev = lock_and_verify_base_revision!(note, attrs)
        revision = next_revision(note)
        id = UUID.generate()

        if not is_nil(note.current_revision_id) do
          Repo.update_all(
            from(r in MemoryRevision,
              where: r.id == ^note.current_revision_id and r.disposition != "rejected"
            ),
            set: [disposition: "superseded"]
          )
        end

        Repo.insert_all(MemoryRevision, [
          %{
            id: id,
            note_id: note.id,
            project_id: note.project_id,
            revision: revision,
            title: String.slice(title, 0, 120),
            summary_line: String.slice(summary_line, 0, 200),
            body_markdown: Bounds.trim_utf8(body_markdown, 8_192),
            authored_by_kind: "human",
            authored_by_user_id: credential.user_id,
            human_verified: true,
            is_quarantined: false,
            disposition: "approved",
            inserted_at: Dreaming.now()
          }
        ])

        # P1-06: Preserve inherited citation and source-turn dependency lineage
        # when editing an existing revision so later source-turn quarantine
        # redacts both the original Dream revision AND any edited descendant.
        if not is_nil(base_rev) do
          inherit_lineage!(base_rev.id, id, prelocked_turns)
        end

        Repo.update_all(from(n in MemoryNote, where: n.id == ^note.id),
          set: [
            current_revision_id: id,
            state: "active",
            lock_version: note.lock_version + 1,
            updated_at: Dreaming.now()
          ]
        )

        %{
          "note_id" => note.id,
          "revision_id" => id,
          "revision" => revision,
          "lock_version" => note.lock_version + 1
        }
      end
      |> Repo.transaction()
      |> unwrap()
    end
  end

  @spec list(term()) :: {:ok, [map()]} | {:error, :forbidden}
  def list(credential) do
    with {:ok, project_ids} <- scope(credential) do
      rows =
        Repo.all(
          from n in MemoryNote,
            join: r in MemoryRevision,
            on: r.id == n.current_revision_id,
            where:
              n.project_id in ^project_ids and n.state in ["active", "proposed_conflict"] and
                not r.is_quarantined and r.disposition != "rejected",
            order_by: [desc: n.updated_at],
            limit: 100,
            select: %{
              note_id: n.id,
              slug: n.slug,
              state: n.state,
              category: n.category,
              revision_id: r.id,
              disposition: r.disposition,
              title: r.title,
              summary_line: r.summary_line
            }
        )

      {:ok,
       Enum.map(rows, fn row ->
         Map.new(row, fn {key, value} -> {Atom.to_string(key), value} end)
       end)}
    end
  end

  defp has_pending_proposals?(note_id, current_revision_id) do
    query =
      from r in MemoryRevision,
        where: r.note_id == ^note_id and r.disposition == "proposed" and not r.is_quarantined

    query =
      if is_nil(current_revision_id),
        do: query,
        else: where(query, [r], r.id != ^current_revision_id)

    Repo.exists?(query)
  end

  defp lock_note_then_revision!(revision_id) do
    rev_uuid = cast_uuid!(revision_id)

    case Repo.one(from r in MemoryRevision, where: r.id == ^rev_uuid, select: r.note_id) do
      nil ->
        Repo.rollback(:not_found)

      note_id ->
        note = fetch_note!(note_id)
        revision = Repo.one!(from r in MemoryRevision, where: r.id == ^rev_uuid, lock: "FOR UPDATE")
        {note, revision}
    end
  end

  defp cast_uuid!(revision_id) do
    case cast_canonical_uuid(revision_id) do
      {:ok, uuid} -> uuid
      :error -> Repo.rollback(:not_found)
    end
  end

  defp fetch_note!(note_id) do
    case cast_canonical_uuid(note_id) do
      {:ok, uuid} ->
        case Repo.one(from n in MemoryNote, where: n.id == ^uuid, lock: "FOR UPDATE") do
          nil -> Repo.rollback(:not_found)
          note -> note
        end

      :error ->
        Repo.rollback(:not_found)
    end
  end

  @canonical_uuid_re ~r/^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$/

  defp cast_canonical_uuid(value) when is_binary(value) do
    if Regex.match?(@canonical_uuid_re, value), do: Ecto.UUID.cast(value), else: :error
  end

  defp cast_canonical_uuid(_), do: :error

  defp verify_expected_note_version!(note, attrs) when is_map(attrs) do
    case Map.get(attrs, "expected_lock_version") do
      nil ->
        if Map.get(attrs, :require_cas, false), do: Repo.rollback(:invalid_version), else: :ok

      expected when is_integer(expected) ->
        if note.lock_version == expected, do: :ok, else: Repo.rollback(:version_conflict)

      _invalid ->
        Repo.rollback(:invalid_version)
    end
  end

  defp verify_expected_note_version!(_note, _attrs), do: :ok

  defp verify_expected_disposition!(revision, attrs) when is_map(attrs) do
    case Map.get(attrs, "expected_disposition") do
      nil ->
        if Map.get(attrs, :require_cas, false), do: Repo.rollback(:invalid_disposition), else: :ok

      expected when is_binary(expected) ->
        if revision.disposition == expected, do: :ok, else: Repo.rollback(:disposition_conflict)

      _invalid ->
        Repo.rollback(:invalid_disposition)
    end
  end

  defp verify_expected_disposition!(_revision, _attrs), do: :ok

  defp validate_edit_text(nil), do: {:ok, ""}
  defp validate_edit_text(val) when is_binary(val), do: {:ok, val}
  defp validate_edit_text(_other), do: {:error, :invalid_input}

  defp lock_and_verify_base_revision!(note, attrs) do
    requested_base = Map.get(attrs, "base_revision_id")

    base_id =
      cond do
        is_nil(requested_base) ->
          if Map.get(attrs, :require_cas, false) and not is_nil(note.current_revision_id) do
            Repo.rollback(:invalid_base_revision)
          else
            note.current_revision_id
          end

        is_binary(requested_base) ->
          case cast_canonical_uuid(requested_base) do
            {:ok, uuid} ->
              if uuid == note.current_revision_id, do: uuid, else: Repo.rollback(:version_conflict)

            :error ->
              Repo.rollback(:version_conflict)
          end

        true ->
          Repo.rollback(:version_conflict)
      end

    case base_id do
      nil ->
        nil

      rev_id ->
        # Lock current revision FOR UPDATE (note -> revision order matches Quarantine & Commit)
        # so concurrent quarantine cannot race with copy-forward lineage inheritance.
        case Repo.one(from r in MemoryRevision, where: r.id == ^rev_id, lock: "FOR UPDATE") do
          nil ->
            Repo.rollback(:not_found)

          %MemoryRevision{is_quarantined: true} ->
            Repo.rollback(:revision_quarantined)

          %MemoryRevision{} = rev ->
            rev
        end
    end
  end

  defp prelock_inherited_turns!(note_uuid, attrs) do
    peeked_rev_id =
      case Map.get(attrs, "base_revision_id") do
        base when is_binary(base) ->
          case cast_canonical_uuid(base) do
            {:ok, uuid} -> uuid
            :error -> nil
          end

        _ ->
          Repo.one(from n in MemoryNote, where: n.id == ^note_uuid, select: n.current_revision_id)
      end

    if is_nil(peeked_rev_id) do
      MapSet.new()
    else
      turn_ids = lineage_turn_ids(peeked_rev_id)

      if turn_ids != [] do
        Repo.query!(
          """
          SELECT id FROM collected_turns
          WHERE id = ANY($1::uuid[])
          ORDER BY id ASC
          FOR KEY SHARE
          """,
          [UUID.dump_all(turn_ids)]
        )
      end

      MapSet.new(turn_ids)
    end
  end

  defp lineage_turn_ids(revision_id) do
    input_turn_ids =
      Repo.all(
        from i in MemoryRevisionInput,
          where: i.revision_id == ^revision_id,
          select: i.turn_id
      )

    citation_turn_ids =
      Repo.all(
        from c in MemoryCitation,
          where: c.revision_id == ^revision_id and not c.is_quarantined,
          select: c.turn_id
      )

    (input_turn_ids ++ citation_turn_ids)
    |> Enum.uniq()
    |> Enum.sort()
  end

  defp inherit_lineage!(base_revision_id, new_revision_id, prelocked_turns) do
    citations =
      Repo.all(
        from c in MemoryCitation,
          where: c.revision_id == ^base_revision_id and not c.is_quarantined
      )

    all_turn_ids = lineage_turn_ids(base_revision_id)

    if all_turn_ids != [] do
      if not Enum.all?(all_turn_ids, &MapSet.member?(prelocked_turns, &1)) do
        Repo.rollback(:revision_superseded)
      end

      quarantined_any? =
        Repo.exists?(
          from t in "collected_turns",
            where: t.id in ^UUID.dump_all(all_turn_ids) and t.is_quarantined
        )

      if quarantined_any? do
        Repo.rollback(:revision_quarantined)
      end

      Repo.insert_all(
        MemoryRevisionInput,
        Enum.map(all_turn_ids, &%{revision_id: new_revision_id, turn_id: &1}),
        on_conflict: :nothing
      )
    end

    if citations != [] do
      Repo.insert_all(
        MemoryCitation,
        Enum.map(citations, fn c ->
          %{
            revision_id: new_revision_id,
            turn_id: c.turn_id,
            session_id: c.session_id,
            incarnation_seq: c.incarnation_seq,
            turn_seq: c.turn_seq,
            is_quarantined: false,
            excerpt: c.excerpt
          }
        end),
        on_conflict: :nothing
      )
    end
  end

  defp next_revision(note) do
    Repo.one(
      from r in MemoryRevision,
        where: r.note_id == ^note.id,
        select: coalesce(max(r.revision), 0)
    ) + 1
  end

  defp scope(credential) do
    case Scope.team_id(credential) do
      {:ok, team_id} ->
        case Scope.project_ids(team_id) do
          [] -> {:error, :forbidden}
          ids -> {:ok, ids}
        end

      _ ->
        {:error, :forbidden}
    end
  end

  defp verify_project!(project_id, project_ids) do
    if project_id in project_ids, do: :ok, else: Repo.rollback(:forbidden)
  end

  defp unwrap({:ok, value}), do: {:ok, value}
  defp unwrap({:error, reason}) when is_atom(reason), do: {:error, reason}
  defp unwrap({:error, _other}), do: {:error, :review_failed}
end
