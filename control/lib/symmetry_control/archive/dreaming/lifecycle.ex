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
  alias SymmetryControl.Archive.MemoryNote
  alias SymmetryControl.Archive.MemoryRevision
  alias SymmetryControl.Archive.Scope
  alias SymmetryControl.Archive.UUID
  alias SymmetryControl.Repo

  @spec approve(term(), binary()) :: {:ok, map()} | {:error, atom()}
  def approve(credential, revision_id) do
    with {:ok, project_ids} <- scope(credential) do
      fn ->
        # Always lock in deterministic order: MemoryNote -> MemoryRevision
        # so concurrent review and edit transactions never deadlock.
        {note, revision} = lock_note_then_revision!(revision_id)
        verify_project!(note.project_id, project_ids)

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
          "state" => "active"
        }
      end
      |> Repo.transaction()
      |> unwrap()
    end
  end

  @spec reject(term(), binary()) :: {:ok, map()} | {:error, atom()}
  def reject(credential, revision_id) do
    with {:ok, project_ids} <- scope(credential) do
      fn ->
        {note, revision} = lock_note_then_revision!(revision_id)
        verify_project!(note.project_id, project_ids)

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
          "state" => state
        }
      end
      |> Repo.transaction()
      |> unwrap()
    end
  end

  @spec supersede(term(), binary(), binary()) :: {:ok, map()} | {:error, atom()}
  def supersede(credential, note_id, by_note_id) do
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

        %{"note_id" => note.id, "superseded_by_note_id" => replacement.id}
      end
      |> Repo.transaction()
      |> unwrap()
    end
  end

  @spec edit(term(), binary(), map()) :: {:ok, map()} | {:error, atom()}
  def edit(credential, note_id, attrs) do
    with {:ok, project_ids} <- scope(credential) do
      fn ->
        note = fetch_note!(cast_uuid!(note_id))
        verify_project!(note.project_id, project_ids)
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
            title: String.slice(to_string(attrs["title"] || ""), 0, 120),
            summary_line: String.slice(to_string(attrs["summary_line"] || ""), 0, 200),
            body_markdown: Bounds.trim_utf8(to_string(attrs["body_markdown"] || ""), 8_192),
            authored_by_kind: "human",
            authored_by_user_id: credential.user_id,
            human_verified: true,
            is_quarantined: false,
            disposition: "approved",
            inserted_at: Dreaming.now()
          }
        ])

        Repo.update_all(from(n in MemoryNote, where: n.id == ^note.id),
          set: [
            current_revision_id: id,
            state: "active",
            lock_version: note.lock_version + 1,
            updated_at: Dreaming.now()
          ]
        )

        %{"note_id" => note.id, "revision_id" => id, "revision" => revision}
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
    case Ecto.UUID.cast(revision_id) do
      {:ok, uuid} -> uuid
      :error -> Repo.rollback(:not_found)
    end
  end

  defp fetch_note!(note_id) do
    case Ecto.UUID.cast(note_id) do
      {:ok, uuid} ->
        case Repo.one(from n in MemoryNote, where: n.id == ^uuid, lock: "FOR UPDATE") do
          nil -> Repo.rollback(:not_found)
          note -> note
        end

      :error ->
        Repo.rollback(:not_found)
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
