defmodule SymmetryControl.Archive.Dreaming.Lifecycle do
  @moduledoc """
  Human review lifecycle for Dream proposals.

  Dream output never silently overwrites human-verified or pinned notes; the
  reviewer can approve a proposal (promoting it to the current revision),
  reject it, supersede a note, or author a human revision.
  """

  import Ecto.Query

  alias SymmetryControl.Archive.Bounds
  alias SymmetryControl.Archive.Dreaming
  alias SymmetryControl.Archive.MemoryNote
  alias SymmetryControl.Archive.MemoryRevision
  alias SymmetryControl.Archive.Scope
  alias SymmetryControl.Repo

  @spec approve(term(), binary()) :: {:ok, map()} | {:error, atom()}
  def approve(credential, revision_id) do
    with {:ok, project_ids} <- scope(credential) do
      fn ->
        revision = Repo.one!(from r in MemoryRevision, where: r.id == ^revision_id, lock: "FOR UPDATE")

        if revision.is_quarantined do
          Repo.rollback(:revision_quarantined)
        end

        note = Repo.one!(from n in MemoryNote, where: n.id == ^revision.note_id, lock: "FOR UPDATE")
        verify_project!(note.project_id, project_ids)

        Repo.update_all(from(r in MemoryRevision, where: r.id == ^revision.id),
          set: [human_verified: true]
        )

        Repo.update_all(from(n in MemoryNote, where: n.id == ^note.id),
          set: [
            current_revision_id: revision.id,
            state: "active",
            lock_version: note.lock_version + 1,
            updated_at: Dreaming.now()
          ]
        )

        %{"note_id" => note.id, "revision_id" => revision.id, "state" => "active"}
      end
      |> Repo.transaction()
      |> unwrap()
    end
  end

  @spec reject(term(), binary()) :: {:ok, map()} | {:error, atom()}
  def reject(credential, revision_id) do
    with {:ok, project_ids} <- scope(credential) do
      fn ->
        revision = Repo.one!(from r in MemoryRevision, where: r.id == ^revision_id, lock: "FOR UPDATE")
        note = Repo.one!(from n in MemoryNote, where: n.id == ^revision.note_id, lock: "FOR UPDATE")
        verify_project!(note.project_id, project_ids)

        state = if note.current_revision_id == revision.id, do: "archived", else: note.state

        Repo.update_all(from(n in MemoryNote, where: n.id == ^note.id),
          set: [state: state, lock_version: note.lock_version + 1, updated_at: Dreaming.now()]
        )

        %{"note_id" => note.id, "revision_id" => revision.id, "state" => state}
      end
      |> Repo.transaction()
      |> unwrap()
    end
  end

  @spec supersede(term(), binary(), binary()) :: {:ok, map()} | {:error, atom()}
  def supersede(credential, note_id, by_note_id) do
    with {:ok, project_ids} <- scope(credential) do
      fn ->
        note = Repo.one!(from n in MemoryNote, where: n.id == ^note_id, lock: "FOR UPDATE")
        replacement = Repo.one!(from n in MemoryNote, where: n.id == ^by_note_id, lock: "FOR UPDATE")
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
        note = Repo.one!(from n in MemoryNote, where: n.id == ^note_id, lock: "FOR UPDATE")
        verify_project!(note.project_id, project_ids)
        revision = next_revision(note)
        id = SymmetryControl.Archive.UUID.generate()

        Repo.insert_all(MemoryRevision, [
          %{
            id: id,
            note_id: note.id,
            project_id: note.project_id,
            revision: revision,
            title: String.slice(to_string(attrs["title"] || ""), 0, 120),
            summary_line: String.slice(to_string(attrs["summary_line"] || ""), 0, 200),
            body_markdown: truncate_bytes(to_string(attrs["body_markdown"] || ""), 8_192),
            authored_by_kind: "human",
            authored_by_user_id: credential.user_id,
            human_verified: true,
            is_quarantined: false,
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
            where: n.project_id in ^project_ids and not r.is_quarantined,
            order_by: [desc: n.updated_at],
            limit: 100,
            select: %{
              note_id: n.id,
              slug: n.slug,
              state: n.state,
              category: n.category,
              revision_id: r.id,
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

  defp truncate_bytes(value, max) do
    {text, _truncated, _total} = Bounds.truncate_text(value, max)
    text
  end
end
