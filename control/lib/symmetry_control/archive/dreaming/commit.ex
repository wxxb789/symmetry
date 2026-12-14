defmodule SymmetryControl.Archive.Dreaming.Commit do
  @moduledoc """
  Fenced Dream commit.

  Inside one transaction: CAS the claim on `(claim_owner, claim_attempt_id)`,
  take `FOR SHARE` locks over every consumed input turn and its parent session
  in ascending UUID order, abort when any dependency is quarantined or its
  payload expired, require at least one validated citation per revision, copy
  all attempt inputs into `memory_revision_inputs`, and mark
  `dream_committed_at` only on `input_kind = 'gathered'` turns.
  """

  import Ecto.Query

  alias SymmetryControl.Archive.Bounds
  alias SymmetryControl.Archive.CollectedSession
  alias SymmetryControl.Archive.CollectedTurn
  alias SymmetryControl.Archive.DreamAttemptInput
  alias SymmetryControl.Archive.DreamBatchClaim
  alias SymmetryControl.Archive.DreamClaimAttempt
  alias SymmetryControl.Archive.Dreaming
  alias SymmetryControl.Archive.MemoryCitation
  alias SymmetryControl.Archive.MemoryNote
  alias SymmetryControl.Archive.MemoryRevision
  alias SymmetryControl.Archive.UUID
  alias SymmetryControl.Repo

  @max_title 120
  @max_summary 200
  @max_body 8_192
  @max_excerpt 400

  @spec commit(binary(), binary(), String.t(), map(), keyword()) ::
          {:ok, map()} | {:error, atom()}
  def commit(claim_id, attempt_id, owner, proposal, opts \\ []) do
    fn ->
      claim =
        Repo.one(from c in DreamBatchClaim, where: c.id == ^claim_id, lock: "FOR UPDATE")

      verify_claim!(claim, attempt_id, owner)

      inputs =
        Repo.all(
          from i in DreamAttemptInput,
            where: i.claim_attempt_id == ^attempt_id,
            select: %{turn_id: i.turn_id, session_id: i.session_id, input_kind: i.input_kind}
        )

      if inputs == [] do
        Repo.rollback(:no_inputs)
      end

      turn_ids = Enum.map(inputs, & &1.turn_id)
      session_ids = inputs |> Enum.map(& &1.session_id) |> Enum.uniq() |> Enum.sort()

      turns =
        Repo.all(
          from t in CollectedTurn,
            where: t.id in ^turn_ids,
            order_by: [asc: t.id],
            lock: "FOR SHARE"
        )

      sessions =
        Repo.all(
          from s in CollectedSession,
            where: s.id in ^session_ids,
            order_by: [asc: s.id],
            lock: "FOR SHARE"
        )

      gathered_set =
        inputs
        |> Enum.filter(&(&1.input_kind == "gathered"))
        |> MapSet.new(& &1.turn_id)

      verify_inputs!(turns, sessions, turn_ids, gathered_set, claim.project_id)

      # P1-5: Verify attempt itself was not revoked or marked `quarantine_pending_abort`.
      attempt_row =
        Repo.one(from a in DreamClaimAttempt, where: a.claim_attempt_id == ^attempt_id, lock: "FOR UPDATE")

      if is_nil(attempt_row) or attempt_row.dispatch_state in ["revoked", "quarantine_pending_abort"] do
        Repo.rollback(:quarantined_input)
      end

      :telemetry.execute(
        [:symmetry_control, :archive, :dreaming, :locked],
        %{count: length(turns)},
        %{claim_attempt_id: attempt_id, claim_id: claim_id}
      )

      turn_map = Map.new(turns, &{&1.id, &1})
      session_project_map = Map.new(sessions, &{&1.id, &1.project_id})
      notes = normalize_notes!(proposal, turn_map, session_project_map, claim.project_id)

      # P1-12: Pre-lock ALL existing affected `memory_notes` in canonical
      # ascending UUID order (matching Quarantine and Lifecycle) BEFORE
      # committing individual proposal items, while preserving the caller's
      # outward proposal order separately.
      locked_notes_by_slug = prelock_existing_notes!(claim.project_id, notes)
      committed = commit_notes_preserving_order!(claim, attempt_id, notes, locked_notes_by_slug)

      mark_gathered!(attempt_id)
      finish_attempt!(attempt_id, Keyword.get(opts, :actual_spend_microusd, 0))
      succeed_claim!(claim_id)

      %{
        "claim_id" => claim_id,
        "claim_attempt_id" => attempt_id,
        "notes" => committed,
        "committed_turn_ids" => gathered_ids(attempt_id),
        "input_turn_count" => length(turn_ids)
      }
    end
    |> Repo.transaction()
    |> case do
      {:ok, result} -> {:ok, result}
      {:error, reason} when is_atom(reason) -> {:error, reason}
      {:error, _other} -> {:error, :commit_failed}
    end
  end

  defp verify_claim!(nil, _attempt_id, _owner), do: Repo.rollback(:stale_claim)

  defp verify_claim!(claim, attempt_id, owner) do
    if claim.state == "claimed" and claim.claim_owner == owner and claim.claim_attempt_id == attempt_id do
      :ok
    else
      Repo.rollback(:stale_claim)
    end
  end

  defp verify_inputs!(turns, sessions, expected_ids, gathered_set, project_id) do
    if length(turns) != length(expected_ids) do
      Repo.rollback(:missing_input)
    end

    # Quarantine of ANY direct (gathered) or transitive (orient_transitive) turn aborts commit.
    if Enum.any?(turns, & &1.is_quarantined) do
      Repo.rollback(:quarantined_input)
    end

    # Legitimately expired transitive lineage (payload_expired_at != nil && !is_quarantined)
    # does NOT block future Dreaming; only gathered evidence must be unexpired.
    if Enum.any?(turns, &(MapSet.member?(gathered_set, &1.id) and not is_nil(&1.payload_expired_at))) do
      Repo.rollback(:expired_input)
    end

    if Enum.any?(sessions, & &1.is_quarantined) do
      Repo.rollback(:quarantined_input)
    end

    if Enum.any?(sessions, &(&1.project_id != project_id)) do
      Repo.rollback(:cross_project_input)
    end

    :ok
  end

  defp gathered_ids(attempt_id) do
    Repo.all(
      from i in DreamAttemptInput,
        where: i.claim_attempt_id == ^attempt_id and i.input_kind == "gathered",
        select: i.turn_id
    )
  end

  defp normalize_notes!(proposal, turn_map, session_project_map, project_id) do
    notes = proposal["notes"] || proposal["revisions"] || []

    if not is_list(notes) or notes == [] do
      Repo.rollback(:empty_proposal)
    end

    Enum.map(notes, fn note ->
      citations = normalize_citations!(note["citations"] || [], turn_map, session_project_map, project_id)
      slug = normalize_slug!(note["slug"])
      category = note["category"]

      if category not in ~w(architecture_decision repo_gotcha verification_recipe team_workflow domain_glossary) do
        Repo.rollback(:invalid_category)
      end

      if citations == [] do
        Repo.rollback(:zero_citation)
      end

      %{
        slug: slug,
        category: category,
        title: truncate(note["title"] || slug, @max_title),
        summary_line: truncate(note["summary_line"] || "", @max_summary),
        body_markdown: Bounds.trim_utf8(to_string(note["body_markdown"] || note["body"] || ""), @max_body),
        citations: citations
      }
    end)
  end

  defp normalize_citations!(citations, turn_map, session_project_map, project_id) when is_list(citations) do
    citations
    |> Enum.map(fn citation ->
      turn_id = citation["turn_id"]
      excerpt = truncate(citation["excerpt"] || "", @max_excerpt)

      case Map.get(turn_map, turn_id) do
        nil ->
          Repo.rollback(:uncited_turn)

        turn ->
          cond do
            Map.get(session_project_map, turn.session_id) != project_id ->
              Repo.rollback(:cross_project_citation)

            not is_nil(turn.payload_expired_at) ->
              Repo.rollback(:expired_citation)

            excerpt == "" or not String.contains?(turn.content_text || "", excerpt) ->
              Repo.rollback(:invalid_citation)

            true ->
              :ok
          end

          %{
            turn_id: turn.id,
            session_id: turn.session_id,
            incarnation_seq: turn.incarnation_seq,
            turn_seq: turn.turn_seq,
            excerpt: excerpt
          }
      end
    end)
    |> Enum.uniq_by(& &1.turn_id)
  end

  defp normalize_citations!(_citations, _turn_map, _session_project_map, _project_id),
    do: Repo.rollback(:invalid_citation)

  defp prelock_existing_notes!(project_id, notes) do
    slugs = notes |> Enum.map(& &1.slug) |> Enum.uniq()

    if slugs == [] do
      %{}
    else
      from(n in MemoryNote,
        where: n.project_id == ^project_id and n.slug in ^slugs,
        order_by: [asc: n.id],
        lock: "FOR UPDATE"
      )
      |> Repo.all()
      |> Map.new(&{&1.slug, &1})
    end
  end

  defp commit_notes_preserving_order!(claim, attempt_id, notes, locked_by_slug) do
    {committed_rev, _final_map} =
      Enum.reduce(notes, {[], locked_by_slug}, fn note, {acc, slug_map} ->
        existing = Map.get(slug_map, note.slug)
        {entry, updated_note_row} = commit_note!(claim, attempt_id, note, existing)
        {[entry | acc], Map.put(slug_map, note.slug, updated_note_row)}
      end)

    Enum.reverse(committed_rev)
  end

  defp commit_note!(claim, attempt_id, note, existing) do
    {note_row, conflict?} = upsert_note!(existing, claim.project_id, note)

    revision_number =
      Repo.one(
        from r in MemoryRevision,
          where: r.note_id == ^note_row.id,
          select: coalesce(max(r.revision), 0)
      ) + 1

    revision_id = UUID.generate()

    Repo.insert_all(MemoryRevision, [
      %{
        id: revision_id,
        note_id: note_row.id,
        project_id: claim.project_id,
        revision: revision_number,
        title: note.title,
        summary_line: note.summary_line,
        body_markdown: note.body_markdown,
        authored_by_kind: "dream_worker",
        human_verified: false,
        is_quarantined: false,
        disposition: "proposed",
        dream_batch_id: claim.id,
        claim_attempt_id: attempt_id,
        inserted_at: Dreaming.now()
      }
    ])

    citation_rows =
      Enum.map(note.citations, fn citation ->
        Map.merge(citation, %{revision_id: revision_id, is_quarantined: false})
      end)

    Repo.insert_all(MemoryCitation, citation_rows)

    copy_inputs!(attempt_id, revision_id)

    final_state =
      cond do
        # Never revive an archived or superseded note into `proposed_conflict`.
        note_row.state in ["archived", "superseded"] ->
          note_row.state

        conflict? ->
          Repo.update_all(from(n in MemoryNote, where: n.id == ^note_row.id),
            set: [state: "proposed_conflict", lock_version: note_row.lock_version + 1, updated_at: Dreaming.now()]
          )

          "proposed_conflict"

        true ->
          if not is_nil(note_row.current_revision_id) do
            Repo.update_all(
              from(r in MemoryRevision,
                where: r.id == ^note_row.current_revision_id and r.disposition == "proposed"
              ),
              set: [disposition: "superseded"]
            )
          end

          Repo.update_all(from(n in MemoryNote, where: n.id == ^note_row.id),
            set: [
              current_revision_id: revision_id,
              state: "active",
              lock_version: note_row.lock_version + 1,
              updated_at: Dreaming.now()
            ]
          )

          "active"
      end

    updated_note_row = %{
      note_row
      | state: final_state,
        current_revision_id:
          if(not conflict? and note_row.state not in ["archived", "superseded"],
            do: revision_id,
            else: note_row.current_revision_id
          ),
        lock_version: note_row.lock_version + 1
    }

    {%{
       "note_id" => note_row.id,
       "revision_id" => revision_id,
       "revision" => revision_number,
       "slug" => note.slug,
       "state" => final_state,
       "citations" => Enum.map(note.citations, & &1.turn_id)
     }, updated_note_row}
  end

  defp upsert_note!(nil, project_id, note) do
    id = UUID.generate()

    Repo.insert_all(MemoryNote, [
      %{
        id: id,
        project_id: project_id,
        slug: note.slug,
        category: note.category,
        state: "active",
        lock_version: 1,
        inserted_at: Dreaming.now(),
        updated_at: Dreaming.now()
      }
    ])

    {Repo.one!(from n in MemoryNote, where: n.id == ^id), false}
  end

  defp upsert_note!(note_row, _project_id, _note) do
    conflict? =
      not is_nil(note_row.pinned_by_user_id) or note_row.state in ["superseded", "archived", "proposed_conflict"] or
        human_current?(note_row)

    {note_row, conflict?}
  end

  defp human_current?(note_row) do
    if is_nil(note_row.current_revision_id) do
      false
    else
      case Repo.one(
             from r in MemoryRevision,
               where: r.id == ^note_row.current_revision_id,
               select: {r.authored_by_kind, r.human_verified}
           ) do
        {"human", _} -> true
        {_, true} -> true
        _ -> false
      end
    end
  end

  defp copy_inputs!(attempt_id, revision_id) do
    Repo.query!(
      """
      INSERT INTO memory_revision_inputs (revision_id, turn_id)
      SELECT $2::uuid, turn_id FROM dream_attempt_inputs WHERE claim_attempt_id = $1::uuid
      ON CONFLICT DO NOTHING
      """,
      [SymmetryControl.UUID.dump(attempt_id), SymmetryControl.UUID.dump(revision_id)]
    )
  end

  defp mark_gathered!(attempt_id) do
    Repo.query!(
      """
      UPDATE collected_turns t
      SET dream_committed_at = now()
      FROM dream_attempt_inputs i
      WHERE i.claim_attempt_id = $1::uuid
        AND i.input_kind = 'gathered'
        AND t.id = i.turn_id
        AND t.dream_committed_at IS NULL
        AND NOT t.is_quarantined
      """,
      [SymmetryControl.UUID.dump(attempt_id)]
    )
  end

  defp finish_attempt!(attempt_id, spend) do
    Repo.update_all(from(a in DreamClaimAttempt, where: a.claim_attempt_id == ^attempt_id),
      set: [actual_spend_microusd: max(spend, 0), dispatch_state: "completed", finished_at: Dreaming.now()]
    )
  end

  defp succeed_claim!(claim_id) do
    Repo.update_all(from(c in DreamBatchClaim, where: c.id == ^claim_id),
      set: [state: "succeeded", updated_at: Dreaming.now()]
    )
  end

  defp normalize_slug!(slug) when is_binary(slug) do
    cleaned =
      slug
      |> String.downcase()
      |> String.replace(~r/[^a-z0-9-]+/u, "-")
      |> String.trim("-")
      |> String.slice(0, 120)

    if cleaned == "", do: Repo.rollback(:invalid_slug), else: cleaned
  end

  defp normalize_slug!(_slug), do: Repo.rollback(:invalid_slug)

  defp truncate(value, max) when is_binary(value), do: String.slice(value, 0, max)
  defp truncate(_value, _max), do: ""
end
