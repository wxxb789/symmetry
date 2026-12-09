defmodule SymmetryControl.Harness do
  @moduledoc """
  Team Harness Bundle revisions, executable artifact approvals, mixed-config
  merge proposals, and per-instance drift/provenance readback.

  A revision is immutable and content-addressed by `manifest_sha256`: republishing
  identical content returns the existing revision instead of creating a second
  authority. Publishing or approving anything that can execute code requires an
  explicit acknowledgement.
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Repo

  @proposal_states ["pending", "consented", "applied", "superseded"]

  @spec current_bundle(String.t()) :: {:ok, map()} | {:error, :instance_not_found}
  def current_bundle(instance_id) do
    case instance_context(instance_id) do
      nil ->
        {:error, :instance_not_found}

      %{team_id: team_id} ->
        {:ok, %{"schema_version" => "symmetry.v2.harness_bundle", "bundle" => bundle_for_team(team_id)}}
    end
  end

  @spec publish(map(), Credential.t()) :: {:ok, {:created | :replayed, map()}} | {:error, term()}
  def publish(body, %Credential{kind: :user_session, user_id: user_id}) do
    revision = body["revision"] || %{}
    artifacts = revision["artifacts"] || []

    with :ok <- validate_artifacts(artifacts),
         :ok <-
           require_executable_acknowledgement(executable_artifacts?(artifacts), body["executable_change_acknowledged"]) do
      team_id = team_for_user!(user_id)

      Repo.transaction(fn ->
        lock_team!(team_id)

        existing =
          Repo.one(
            from r in "harness_bundle_revisions",
              where: r.team_id == ^team_id and r.manifest_sha256 == ^revision["manifest_sha256"],
              select: %{id: r.id, revision: r.revision, manifest_sha256: r.manifest_sha256, bundle_oid: r.bundle_oid}
          )

        if existing do
          {:replayed, bundle_response(team_id)}
        else
          next_revision =
            Repo.one(
              from r in "harness_bundle_revisions",
                where: r.team_id == ^team_id,
                select: max(r.revision)
            ) || 0

          Repo.insert_all(
            "harness_bundle_revisions",
            [
              %{
                team_id: team_id,
                revision: next_revision + 1,
                bundle_oid: revision["git_commit_oid"] || "",
                manifest: %{"artifacts" => artifacts},
                manifest_sha256: revision["manifest_sha256"],
                origin: "ui",
                note: body["note"] || "",
                executable_change: executable_artifacts?(artifacts),
                approved_by_user_id: dump_uuid(user_id),
                approved_at: now(),
                inserted_at: now()
              }
            ],
            returning: [:id]
          )

          {:created, bundle_response(team_id)}
        end
      end)
    end
  end

  def publish(_body, _credential), do: {:error, :unauthorized}

  @spec approvals(String.t()) :: {:ok, map()} | {:error, :instance_not_found}
  def approvals(instance_id) do
    case instance_context(instance_id) do
      nil ->
        {:error, :instance_not_found}

      %{team_id: team_id} ->
        rows =
          Repo.all(
            from a in "harness_artifact_approvals",
              where: a.team_id == ^team_id and is_nil(a.revoked_at),
              order_by: [asc: a.artifact_id, asc: a.content_sha256],
              select: %{
                artifact_id: a.artifact_id,
                content_sha256: a.content_sha256,
                approved_by_user_id: a.approved_by_user_id,
                approved_at: a.approved_at
              }
          )

        {:ok, approvals_payload(rows)}
    end
  end

  @spec approve(String.t(), map(), Credential.t()) :: {:ok, map()} | {:error, term()}
  def approve(instance_id, body, %Credential{kind: :user_session, user_id: user_id}) do
    with :ok <- require_approval_acknowledgement(body["executable_change_acknowledged"]) do
      case instance_context(instance_id) do
        nil ->
          {:error, :instance_not_found}

        %{team_id: team_id} ->
          bundle = bundle_for_team(team_id)

          cond do
            is_nil(bundle) ->
              {:error, :harness_bundle_missing}

            not artifact_in_bundle?(bundle, body["artifact_id"], body["content_sha256"]) ->
              {:error, :artifact_not_in_bundle}

            true ->
              now = now()

              Repo.insert_all(
                "harness_artifact_approvals",
                [
                  %{
                    team_id: team_id,
                    artifact_id: body["artifact_id"],
                    content_sha256: body["content_sha256"],
                    approved_by_user_id: dump_uuid(user_id),
                    approved_at: now,
                    inserted_at: now,
                    updated_at: now
                  }
                ],
                on_conflict: {:replace, [:approved_by_user_id, :approved_at, :revoked_at, :updated_at]},
                conflict_target: [:team_id, :artifact_id, :content_sha256],
                returning: [:artifact_id, :content_sha256, :approved_by_user_id, :approved_at]
              )

              approvals(instance_id)
          end
      end
    end
  end

  def approve(_instance_id, _body, _credential), do: {:error, :unauthorized}

  @spec submit_proposal(String.t(), map(), Credential.t()) :: {:ok, map()} | {:error, term()}
  def submit_proposal(instance_id, body, %Credential{kind: :instance_token, instance_id: instance_id}) do
    case instance_context(instance_id) do
      nil ->
        {:error, :instance_not_found}

      %{team_id: team_id, id: instance_bin} ->
        Repo.transaction(fn ->
          existing =
            Repo.one(
              from p in "harness_merge_proposals",
                where: p.instance_id == ^instance_bin and p.proposal_id == ^body["proposal_id"],
                select: %{id: p.id, state: p.state},
                lock: "FOR UPDATE"
            )

          cond do
            is_nil(existing) ->
              now = now()

              Repo.insert_all("harness_merge_proposals", [
                %{
                  team_id: team_id,
                  instance_id: instance_bin,
                  proposal_id: body["proposal_id"],
                  artifact_id: body["artifact_id"],
                  target_path: body["target_path"],
                  bundle_revision_id: cast_uuid(body["bundle_revision_id"]),
                  manifest_sha256: body["manifest_sha256"],
                  content_sha256: body["content_sha256"],
                  base_content_sha256: body["base_content_sha256"] || "",
                  unified_diff: body["unified_diff"],
                  managed_keys: body["managed_keys"] || [],
                  state: "pending",
                  inserted_at: now,
                  updated_at: now
                }
              ])

              proposal_ack(body["proposal_id"], body["artifact_id"], "pending", now)

            existing.state == "pending" ->
              Repo.update_all(
                from(p in "harness_merge_proposals", where: p.id == ^existing.id),
                set: [
                  unified_diff: body["unified_diff"],
                  content_sha256: body["content_sha256"],
                  base_content_sha256: body["base_content_sha256"] || "",
                  manifest_sha256: body["manifest_sha256"],
                  updated_at: now()
                ]
              )

              proposal_ack(body["proposal_id"], body["artifact_id"], "pending", now())

            true ->
              Repo.rollback(:proposal_already_decided)
          end
        end)
    end
  end

  def submit_proposal(_instance_id, _body, _credential), do: {:error, :unauthorized}

  @spec consent(String.t(), map(), Credential.t()) :: {:ok, map()} | {:error, term()}
  def consent(proposal_id, body, %Credential{kind: :user_session, user_id: user_id}) do
    if body["consent"] == true do
      team_id = team_for_user!(user_id)

      Repo.transaction(fn ->
        proposal =
          Repo.one(
            from p in "harness_merge_proposals",
              where: p.proposal_id == ^proposal_id and p.team_id == ^team_id,
              select: %{
                id: p.id,
                artifact_id: p.artifact_id,
                state: p.state,
                consented_by_user_id: p.consented_by_user_id
              },
              lock: "FOR UPDATE"
          )

        cond do
          is_nil(proposal) ->
            Repo.rollback(:proposal_not_found)

          proposal.state == "consented" ->
            proposal_ack(proposal_id, proposal.artifact_id, "consented", now())

          proposal.state != "pending" ->
            Repo.rollback(:proposal_already_decided)

          true ->
            now = now()

            Repo.update_all(
              from(p in "harness_merge_proposals", where: p.id == ^proposal.id),
              set: [
                state: "consented",
                consented_by_user_id: dump_uuid(user_id),
                consented_at: now,
                updated_at: now
              ]
            )

            proposal_ack(proposal_id, proposal.artifact_id, "consented", now)
        end
      end)
    else
      {:error, :consent_required}
    end
  end

  def consent(_proposal_id, _body, _credential), do: {:error, :unauthorized}

  @spec drift(String.t()) :: {:ok, map()} | {:error, :harness_status_missing | :instance_not_found}
  def drift(instance_id) do
    case instance_context(instance_id) do
      nil ->
        {:error, :instance_not_found}

      %{id: instance_bin} ->
        status =
          Repo.one(
            from s in "instance_harness_status",
              where: s.instance_id == ^instance_bin,
              select: %{
                bundle_revision_id: s.bundle_revision_id,
                manifest_sha256: s.manifest_sha256,
                drift: s.drift,
                provenance: s.provenance,
                reported_at: s.reported_at
              }
          )

        if is_nil(status) do
          {:error, :harness_status_missing}
        else
          proposals =
            Repo.all(
              from p in "harness_merge_proposals",
                where: p.instance_id == ^instance_bin and p.state in @proposal_states,
                order_by: [asc: p.inserted_at, asc: p.proposal_id],
                select: %{
                  proposal_id: p.proposal_id,
                  artifact_id: p.artifact_id,
                  target_path: p.target_path,
                  state: p.state,
                  created_at: p.inserted_at
                }
            )

          drift = status.drift || empty_drift()

          {:ok,
           %{
             "schema_version" => "symmetry.v2.harness_drift",
             "instance_id" => instance_id,
             "bundle_revision_id" => uuid_text(status.bundle_revision_id),
             "manifest_sha256" => status.manifest_sha256,
             "clean" => drift_clean?(drift),
             "drift" => normalize_drift(drift),
             "provenance" => (status.provenance || %{})["entries"] || [],
             "merge_proposals" => Enum.map(proposals, &proposal_payload/1),
             "reported_at" => iso8601(status.reported_at)
           }}
        end
    end
  end

  defp bundle_for_team(team_id) do
    from(r in "harness_bundle_revisions",
      where: r.team_id == ^team_id and not is_nil(r.manifest_sha256),
      order_by: [desc: r.revision],
      limit: 1,
      select: %{
        id: r.id,
        revision: r.revision,
        manifest_sha256: r.manifest_sha256,
        bundle_oid: r.bundle_oid,
        manifest: r.manifest,
        approved_by_user_id: r.approved_by_user_id,
        approved_at: r.approved_at
      }
    )
    |> Repo.one()
    |> case do
      nil ->
        nil

      row ->
        %{
          "revision_id" => uuid_text(row.id),
          "revision" => row.revision,
          "manifest_sha256" => row.manifest_sha256,
          "git_commit_oid" => row.bundle_oid || "",
          "approved_by_user_id" => uuid_text(row.approved_by_user_id),
          "approved_at" => iso8601(row.approved_at),
          "artifacts" => (row.manifest || %{})["artifacts"] || []
        }
    end
  end

  defp bundle_response(team_id) do
    %{"schema_version" => "symmetry.v2.harness_bundle", "bundle" => bundle_for_team(team_id)}
  end

  defp approvals_payload(rows) do
    %{
      "schema_version" => "symmetry.v2.harness_approvals",
      "approvals" =>
        Enum.map(rows, fn row ->
          %{
            "artifact_id" => row.artifact_id,
            "content_sha256" => row.content_sha256,
            "approved_by_user_id" => uuid_text(row.approved_by_user_id),
            "approved_at" => iso8601(row.approved_at)
          }
        end)
    }
  end

  defp proposal_ack(proposal_id, artifact_id, state, updated_at) do
    %{
      "schema_version" => "symmetry.v2.harness_merge_proposal_ack",
      "proposal_id" => proposal_id,
      "artifact_id" => artifact_id,
      "state" => state,
      "updated_at" => iso8601(updated_at)
    }
  end

  defp proposal_payload(row) do
    %{
      "proposal_id" => row.proposal_id,
      "artifact_id" => row.artifact_id,
      "target_path" => row.target_path,
      "state" => row.state,
      "created_at" => iso8601(row.created_at)
    }
  end

  defp artifact_in_bundle?(bundle, artifact_id, content_sha256) do
    Enum.any?(bundle["artifacts"], fn artifact ->
      artifact["id"] == artifact_id and artifact["content_sha256"] == content_sha256
    end)
  end

  defp validate_artifacts(artifacts) when is_list(artifacts) do
    ids = Enum.map(artifacts, & &1["id"])

    cond do
      length(ids) != length(Enum.uniq(ids)) -> {:error, :duplicate_artifact_id}
      Enum.any?(artifacts, &unsafe_target?/1) -> {:error, :unsafe_target_path}
      true -> :ok
    end
  end

  defp validate_artifacts(_artifacts), do: {:error, :invalid_artifacts}

  defp unsafe_target?(%{"target_path" => target_path, "files" => files}) do
    path_segments = String.split(target_path, ["/", "\\"])

    Enum.any?(path_segments, &(&1 == "..")) or String.contains?(target_path, <<0>>) or
      Enum.any?(files || [], fn file ->
        segments = String.split(file["path"] || "", ["/", "\\"])
        Enum.any?(segments, &(&1 == "..")) or String.starts_with?(file["path"] || "", "/")
      end)
  end

  defp unsafe_target?(_artifact), do: true

  defp executable_artifacts?(artifacts) do
    Enum.any?(artifacts, fn artifact ->
      artifact["kind"] == "mcp_server" or Enum.any?(artifact["files"] || [], &executable_file?/1)
    end)
  end

  defp executable_file?(file) do
    mode = file["mode"] || 0
    content = decode_base64(file["content_base64"] || "")

    Bitwise.band(mode, 0o111) != 0 or String.starts_with?(content, "#!")
  end

  defp decode_base64(value) do
    case Base.decode64(value) do
      {:ok, decoded} -> decoded
      :error -> ""
    end
  end

  defp require_approval_acknowledgement(true), do: :ok
  defp require_approval_acknowledgement(_other), do: {:error, :executable_change_unacknowledged}

  defp require_executable_acknowledgement(false, _acknowledged), do: :ok
  defp require_executable_acknowledgement(true, true), do: :ok
  defp require_executable_acknowledgement(true, _other), do: {:error, :executable_change_unacknowledged}

  defp instance_context(instance_id) do
    Repo.one(
      from i in "instances",
        join: u in "users",
        on: u.id == i.owner_user_id,
        where: i.id == ^dump_uuid(instance_id),
        select: %{id: i.id, team_id: u.team_id, owner_user_id: i.owner_user_id}
    )
  end

  defp team_for_user!(user_id) do
    case Repo.one(from u in "users", where: u.id == ^dump_uuid(user_id), select: u.team_id) do
      nil -> Repo.rollback(:user_not_found)
      team_id -> team_id
    end
  end

  defp lock_team!(team_id) do
    Repo.one!(from t in "teams", where: t.id == ^team_id, select: t.id, lock: "FOR UPDATE")
  end

  defp drift_clean?(drift) do
    Enum.all?(["missing", "modified", "untracked", "pending_approval", "merge_required"], fn key ->
      (drift[key] || []) == []
    end)
  end

  defp normalize_drift(drift) do
    Map.new(["missing", "modified", "untracked", "pending_approval", "merge_required"], fn key ->
      {key, drift[key] || []}
    end)
  end

  defp empty_drift do
    %{
      "missing" => [],
      "modified" => [],
      "untracked" => [],
      "pending_approval" => [],
      "merge_required" => []
    }
  end

  defp iso8601(nil), do: nil
  defp iso8601(%DateTime{} = value), do: DateTime.to_iso8601(value)
  defp iso8601(value), do: to_string(value)

  defp cast_uuid(nil), do: nil
  defp cast_uuid(<<_::128>> = value), do: value
  defp cast_uuid(value), do: Ecto.UUID.dump!(value)

  defp dump_uuid(nil), do: nil
  defp dump_uuid(<<_::128>> = value), do: value

  defp dump_uuid(value) do
    case Ecto.UUID.dump(value) do
      {:ok, binary} -> binary
      :error -> nil
    end
  end

  defp uuid_text(nil), do: nil
  defp uuid_text(<<_::128>> = value), do: Ecto.UUID.load!(value)
  defp uuid_text(value), do: value

  defp now, do: DateTime.utc_now()
end
