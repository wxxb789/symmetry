defmodule SymmetryControl.Worktrees do
  @moduledoc """
  Physical worktree registration, heartbeat bookkeeping, and the single-writer
  claim keyed by `(instance_id, worktree_id)`.

  Registration collapses every caller path alias onto one Control row because the
  daemon submits host filesystem identity, not a path. The writer claim is never
  released by turn completion or a lease: only the same owning run may release it
  and only with a durable `WaitStopped` proof.
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Repo
  alias SymmetryControl.UUID
  alias SymmetryControl.Worktrees.WriterLock

  @type register_error ::
          :unauthorized
          | :instance_mismatch
          | :worktree_identity_conflict
          | :worktree_not_found

  @ack_schema "symmetry.v2.worktree_ack"

  @spec register(map(), Credential.t()) ::
          {:ok, {:created | :updated, map()}} | {:error, register_error()}
  def register(attrs, %Credential{kind: :instance_token, instance_id: instance_id}) do
    with :ok <- same_instance(attrs["instance_id"], instance_id) do
      Repo.transaction(fn ->
        # R2-P2-01: Read instance metadata with `FOR KEY SHARE` (never `FOR UPDATE` before
        # `worktrees`!) so `register/2` and `heartbeat/2` NEVER form an `instances <-> worktrees`
        # lock cycle with `claim/2` and `release/2` (which lock `worktrees` then `instances`)!
        instance = instance_row_shared!(instance_id)

        # R2-P2-01: Concurrent first registration uses `ON CONFLICT DO NOTHING` (with NO
        # conflict_target so ANY unique index on `(instance_id, git_dir_fs_id | toplevel_fs_id |
        # local_worktree_id)` is handled cleanly without an unhandled unique-constraint crash!),
        # then locks all matching worktree rows in ONE canonical `ORDER BY id ASC` order!
        case try_insert_worktree(instance, attrs) do
          {:inserted, worktree_id} ->
            {:created, registration_ack(instance_id, worktree_id, instance, attrs, "created")}

          :conflict ->
            matches = lock_matching_worktrees!(instance.id, attrs)

            case matches do
              [existing] ->
                if identity_matches?(existing, attrs) do
                  worktree_id = update_worktree!(existing.id, existing.read_only, attrs)
                  {:updated, registration_ack(instance_id, worktree_id, instance, attrs, "updated")}
                else
                  Repo.rollback(:worktree_identity_conflict)
                end

              _other ->
                Repo.rollback(:worktree_identity_conflict)
            end
        end
      end)
    end
  end

  def register(_attrs, _credential), do: {:error, :unauthorized}

  @spec heartbeat(map(), Credential.t()) :: {:ok, map()} | {:error, term()}
  def heartbeat(attrs, %Credential{kind: :instance_token, instance_id: instance_id}) do
    with :ok <- same_instance(attrs["instance_id"], instance_id) do
      Repo.transaction(fn ->
        # R2-P2-01: Acquire `worktrees FOR UPDATE` in ONE canonical `ORDER BY id ASC` order
        # (identical to `register/2`!) BEFORE updating `instances.last_heartbeat_at`, matching the
        # canonical `task -> worktree -> claim -> instance` global lock order across ALL four
        # functions (`register`, `heartbeat`, `claim`, `release`) with ZERO cycles!
        instance = instance_row_shared!(instance_id)
        now = now()
        worktrees = attrs["worktrees"] || []
        incoming_by_local = Map.new(worktrees, fn entry -> {entry["local_worktree_id"], entry["read_only"] || %{}} end)
        local_ids = Map.keys(incoming_by_local)

        locked_rows =
          if local_ids == [] do
            []
          else
            Repo.all(
              from(w in "worktrees",
                where: w.instance_id == ^instance.id and w.local_worktree_id in ^local_ids,
                order_by: [asc: w.id],
                select: %{id: w.id, local_worktree_id: w.local_worktree_id, read_only: w.read_only},
                lock: "FOR UPDATE"
              )
            )
          end

        if length(locked_rows) != length(local_ids), do: Repo.rollback(:worktree_not_registered)

        Enum.each(locked_rows, fn existing ->
          incoming = Map.fetch!(incoming_by_local, existing.local_worktree_id)

          # P2-09: Merge/preserve projected `diff_stat` and `patch_preview` fields on normal
          # heartbeats instead of clobbering the entire `read_only` map when heartbeat only
          # reports summary fields!
          merged_read_only = preserve_projected_diff_fields(existing.read_only, incoming)

          Repo.update_all(
            from(w in "worktrees", where: w.id == ^existing.id),
            set: [read_only: merged_read_only, reported_at: now, updated_at: now]
          )
        end)

        harness = attrs["harness"] || %{}
        provenance = harness["provenance"] || %{}

        case validate_bundle_reference(instance.team_id, harness["bundle_revision_id"]) do
          :ok ->
            Repo.update_all(
              from(i in "instances", where: i.id == ^instance.id),
              set: [last_heartbeat_at: now, updated_at: now]
            )

            Repo.insert_all(
              "instance_harness_status",
              [
                %{
                  instance_id: instance.id,
                  bundle_revision_id: cast_uuid(harness["bundle_revision_id"]),
                  manifest_sha256: harness["manifest_sha256"],
                  drift: harness["drift"] || %{},
                  provenance: %{"entries" => provenance},
                  harnesses: %{"reports" => attrs["harnesses"] || []},
                  generated_at: cast_datetime(attrs["generated_at"]),
                  reported_at: now,
                  inserted_at: now,
                  updated_at: now
                }
              ],
              on_conflict:
                {:replace,
                 [
                   :bundle_revision_id,
                   :manifest_sha256,
                   :drift,
                   :provenance,
                   :harnesses,
                   :generated_at,
                   :reported_at,
                   :updated_at
                 ]},
              conflict_target: :instance_id
            )

          {:error, reason} ->
            Repo.rollback(reason)
        end

        %{
          instance_id: instance_id,
          team_id: uuid_text(instance.team_id),
          accepted_at: now,
          registered_worktrees: length(worktrees),
          bundle: current_bundle_summary(instance.team_id)
        }
      end)
    end
  end

  def heartbeat(_attrs, _credential), do: {:error, :unauthorized}

  @spec claim(map(), Credential.t()) :: {:ok, map()} | {:error, term()}
  def claim(attrs, %Credential{kind: :instance_token, instance_id: instance_id} = credential) do
    with {:ok, worktree_id} <- resolve_worktree_id(instance_id, attrs),
         {:ok, result} <-
           WriterLock.acquire!(
             worktree_id,
             credential,
             %{
               run_id: attrs["owner_run_id"],
               claim_id: attrs["claim_id"],
               generation: attrs["generation"],
               runtime_epoch: attrs["runtime_epoch"],
               owner_session_id: attrs["owner_session_id"],
               launch_id: attrs["launch_id"],
               receipt_id: attrs["receipt_id"]
             },
             require_task_worktree: true
           ) do
      ack_payload = ack(instance_id, worktree_id, attrs, result.state, result.lock_version, result.outcome)
      {:ok, ack_payload}
    else
      {:error, reason} -> {:error, claim_error(reason)}
    end
  end

  def claim(_attrs, _credential), do: {:error, :unauthorized}

  @spec release(map(), Credential.t()) :: {:ok, map()} | {:error, term()}
  def release(attrs, %Credential{kind: :instance_token, instance_id: instance_id} = credential) do
    with {:ok, worktree_id} <- resolve_worktree_id(instance_id, attrs),
         {:ok, result} <-
           WriterLock.release!(worktree_id, credential, %{
             run_id: attrs["owner_run_id"],
             claim_id: attrs["claim_id"],
             generation: attrs["generation"],
             runtime_epoch: attrs["runtime_epoch"],
             owner_session_id: attrs["owner_session_id"],
             launch_id: attrs["launch_id"],
             receipt_id: attrs["receipt_id"],
             stop_proof: attrs["stop_proof"]
           }) do
      ack_payload = ack(instance_id, worktree_id, attrs, "unclaimed", result.lock_version, "released")
      {:ok, ack_payload}
    else
      {:error, reason} -> {:error, claim_error(reason)}
    end
  end

  def release(_attrs, _credential), do: {:error, :unauthorized}

  defp resolve_worktree_id(instance_id, attrs) do
    local_worktree_id = attrs["local_worktree_id"]
    instance_bin = dump_uuid(instance_id)

    case Repo.one(
           from(w in "worktrees",
             where: w.instance_id == ^instance_bin and w.local_worktree_id == ^local_worktree_id,
             select: w.id
           )
         ) do
      nil -> {:error, :worktree_not_found}
      id -> {:ok, uuid_text(id)}
    end
  end

  # The daemon claim endpoint has one documented rejection for claim conflicts; the
  # writer lock reports each precise cause so callers outside the wire boundary keep it.
  defp claim_error(:worktree_not_found), do: :worktree_not_found
  defp claim_error(:unauthorized), do: :unauthorized
  defp claim_error(:run_not_found), do: :run_not_found
  defp claim_error(:run_not_writer), do: :run_not_writer
  defp claim_error(:unproven_stop), do: :unproven_stop
  defp claim_error(_reason), do: :worktree_claim_conflict

  defp registration_ack(instance_id, worktree_id_bin, instance, attrs, outcome) do
    claim = WriterLock.lock!(instance.id, worktree_id_bin)
    state = if claim && claim.owner_run_id, do: "writer", else: "unclaimed"
    lock_version = if claim, do: claim.lock_version, else: 1
    owner = claim && claim.owner_run_id

    %{
      schema_version: @ack_schema,
      instance_id: instance_id,
      worktree_id: uuid_text(worktree_id_bin),
      local_worktree_id: attrs["worktree_id"],
      owner_run_id: if(state == "writer", do: uuid_text(owner)),
      owner_session_id: nil,
      state: state,
      lock_version: lock_version,
      outcome: outcome
    }
  end

  defp try_insert_worktree(instance, attrs) do
    now = now()

    row = %{
      instance_id: instance.id,
      local_worktree_id: attrs["worktree_id"],
      git_dir_fs_id: attrs["git_dir_fs_id"],
      toplevel_fs_id: attrs["toplevel_fs_id"],
      git_common_dir_fs_id: attrs["git_common_dir_fs_id"] || "",
      display_path: attrs["display_path"] || attrs["toplevel"],
      read_only: attrs["read_only"] || %{},
      reported_at: now,
      inserted_at: now,
      updated_at: now
    }

    case Repo.insert_all("worktrees", [row], on_conflict: :nothing, returning: [:id]) do
      {1, [%{id: id}]} -> {:inserted, id}
      {0, _rows} -> :conflict
    end
  end

  defp lock_matching_worktrees!(instance_bin, attrs) do
    Repo.all(
      from w in "worktrees",
        where:
          w.instance_id == ^instance_bin and
            (w.git_dir_fs_id == ^attrs["git_dir_fs_id"] or
               w.toplevel_fs_id == ^attrs["toplevel_fs_id"] or
               w.local_worktree_id == ^attrs["worktree_id"]),
        order_by: [asc: w.id],
        select: %{
          id: w.id,
          local_worktree_id: w.local_worktree_id,
          git_dir_fs_id: w.git_dir_fs_id,
          toplevel_fs_id: w.toplevel_fs_id,
          read_only: w.read_only
        },
        lock: "FOR UPDATE"
    )
  end

  defp update_worktree!(id, existing_read_only, attrs) do
    now = now()
    merged_read_only = preserve_projected_diff_fields(existing_read_only, attrs["read_only"] || %{})

    Repo.update_all(
      from(w in "worktrees", where: w.id == ^id),
      set: [
        display_path: attrs["display_path"] || attrs["toplevel"],
        git_common_dir_fs_id: attrs["git_common_dir_fs_id"] || "",
        read_only: merged_read_only,
        reported_at: now,
        updated_at: now
      ]
    )

    id
  end

  defp identity_matches?(existing, attrs) do
    existing.local_worktree_id == attrs["worktree_id"] and
      existing.git_dir_fs_id == attrs["git_dir_fs_id"] and
      existing.toplevel_fs_id == attrs["toplevel_fs_id"]
  end

  # R2-P2-01: Use `FOR KEY SHARE` for instance lookup/existence checks (compatible with
  # PostgreSQL FK checks and `UPDATE instances SET last_heartbeat_at = ...` `FOR NO KEY UPDATE`
  # without ever conflicting with `worktrees FOR UPDATE` across concurrent transactions!).
  defp instance_row_shared!(instance_id) do
    instance =
      Repo.one(
        from i in "instances",
          join: u in "users",
          on: u.id == i.owner_user_id,
          where: i.id == ^dump_uuid(instance_id),
          select: %{id: i.id, team_id: u.team_id},
          lock: "FOR KEY SHARE"
      )

    instance || Repo.rollback(:instance_not_found)
  end

  defp preserve_projected_diff_fields(existing, incoming) when is_map(existing) and is_map(incoming) do
    preserved = Map.take(existing, ["diff_stat", "patch_preview"])
    Map.merge(preserved, incoming)
  end

  defp preserve_projected_diff_fields(_existing, incoming), do: incoming

  defp validate_bundle_reference(_team_id, nil), do: :ok

  defp validate_bundle_reference(team_id, revision_id) do
    case dump_uuid(revision_id) do
      nil ->
        {:error, :bundle_revision_not_found}

      revision ->
        if Repo.one(
             from r in "harness_bundle_revisions",
               where: r.id == ^revision and r.team_id == ^team_id,
               select: r.id
           ) do
          :ok
        else
          {:error, :bundle_revision_not_found}
        end
    end
  end

  defp ack(instance_id, worktree_id, attrs, state, lock_version, outcome) do
    %{
      schema_version: @ack_schema,
      instance_id: instance_id,
      worktree_id: uuid_text(worktree_id),
      local_worktree_id: attrs["local_worktree_id"] || attrs["worktree_id"],
      owner_run_id: if(state == "writer", do: attrs["owner_run_id"]),
      owner_session_id: if(state == "writer", do: attrs["owner_session_id"]),
      state: state,
      lock_version: lock_version,
      outcome: outcome
    }
  end

  defp current_bundle_summary(team_id) do
    from(r in "harness_bundle_revisions",
      where: r.team_id == ^team_id and not is_nil(r.manifest_sha256),
      order_by: [desc: r.revision],
      limit: 1,
      select: %{revision_id: r.id, revision: r.revision, manifest_sha256: r.manifest_sha256}
    )
    |> Repo.one()
    |> case do
      nil -> nil
      bundle -> Map.update!(bundle, :revision_id, &uuid_text/1)
    end
  end

  defp same_instance(value, instance_id), do: if(value == instance_id, do: :ok, else: {:error, :instance_mismatch})

  defp cast_datetime(nil), do: nil

  defp cast_datetime(value) when is_binary(value) do
    case DateTime.from_iso8601(value) do
      {:ok, parsed, _offset} -> parsed
      _other -> nil
    end
  end

  defp cast_datetime(value), do: value

  defp cast_uuid(value), do: UUID.dump_or_nil(value)
  defp dump_uuid(value), do: UUID.dump_or_nil(value)

  defp uuid_text(value), do: UUID.string(value)
  defp now, do: DateTime.utc_now()
end
