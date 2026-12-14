defmodule SymmetryControl.Portal.Fleet do
  @moduledoc """
  Portal read projection for Instances, CLI capability matrices, Harness Bundle
  revision history, executable artifact approvals, and mixed-config merge proposals.
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Archive.Scope
  alias SymmetryControl.HarnessArtifacts
  alias SymmetryControl.Params
  alias SymmetryControl.Repo
  alias SymmetryControl.UUID
  alias SymmetryControlWeb.Presence

  @drift_keys ~w(missing modified untracked pending_approval merge_required)

  @spec fleet_overview(Credential.t()) :: {:ok, map()} | {:error, :forbidden}
  def fleet_overview(%Credential{kind: :user_session} = credential) do
    with {:ok, team_id} <- Scope.team_id(credential) do
      team_bin = Ecto.UUID.dump!(team_id)
      online_ids = live_presence_instance_ids(team_id)

      instances =
        Repo.all(
          from i in "instances",
            join: u in "users",
            on: u.id == i.owner_user_id,
            left_join: s in "instance_harness_status",
            on: s.instance_id == i.id,
            where: u.team_id == ^team_bin and is_nil(i.revoked_at),
            order_by: [asc: u.display_name, asc: i.hostname],
            limit: 200,
            select: %{
              id: i.id,
              owner_user_id: i.owner_user_id,
              member_name: u.display_name,
              instance_kind: i.instance_kind,
              hostname: i.hostname,
              os: i.os,
              arch: i.arch,
              status: i.status,
              bundle_revision_id: s.bundle_revision_id,
              manifest_sha256: s.manifest_sha256,
              drift: s.drift,
              provenance: s.provenance,
              harnesses: s.harnesses,
              reported_at: s.reported_at
            }
        )

      # P2-08: Load only lightweight metadata for revision history (never 20 full manifests).
      revisions =
        Repo.all(
          from r in "harness_bundle_revisions",
            left_join: u in "users",
            on: u.id == r.approved_by_user_id,
            where: r.team_id == ^team_bin and not is_nil(r.manifest_sha256),
            order_by: [desc: r.revision],
            limit: 20,
            select: %{
              id: r.id,
              revision: r.revision,
              manifest_sha256: r.manifest_sha256,
              bundle_oid: r.bundle_oid,
              origin: r.origin,
              note: r.note,
              executable_change: r.executable_change,
              approved_by_name: u.display_name,
              approved_at: r.approved_at,
              inserted_at: r.inserted_at
            }
        )

      latest = List.first(revisions)

      latest_manifest =
        if latest do
          Repo.one(
            from r in "harness_bundle_revisions",
              where: r.id == ^latest.id,
              select: r.manifest
          )
        end

      rev_map = Map.new(revisions, fn r -> {UUID.string(r.id), r.revision} end)

      # P2-08: Filter approvals in SQL by exact `(artifact_id, content_sha256)` pairs via
      # PostgreSQL `unnest` instead of independent `IN` sets so crossed historical pairs
      # are never fetched from the database.
      current_artifacts = (latest_manifest || %{})["artifacts"] || []

      exact_pairs =
        current_artifacts
        |> Enum.flat_map(fn
          %{"id" => id, "content_sha256" => sha} when is_binary(id) and is_binary(sha) -> [{id, sha}]
          _ -> []
        end)
        |> Enum.uniq()

      approvals =
        if exact_pairs == [] do
          MapSet.new()
        else
          {pair_ids, pair_shas} = Enum.unzip(exact_pairs)

          from(a in "harness_artifact_approvals",
            where:
              a.team_id == ^team_bin and is_nil(a.revoked_at) and
                fragment(
                  "(?, ?) IN (SELECT * FROM unnest(?::text[], ?::text[]))",
                  a.artifact_id,
                  a.content_sha256,
                  ^pair_ids,
                  ^pair_shas
                ),
            select: %{artifact_id: a.artifact_id, content_sha256: a.content_sha256}
          )
          |> Repo.all()
          |> MapSet.new(fn a -> {a.artifact_id, a.content_sha256} end)
        end

      proposals =
        Repo.all(
          from p in "harness_merge_proposals",
            join: i in "instances",
            on: i.id == p.instance_id,
            where: p.team_id == ^team_bin and p.state in ["pending", "consented", "applied"],
            order_by: [desc: p.inserted_at],
            limit: 50,
            select: %{
              proposal_id: p.proposal_id,
              instance_id: p.instance_id,
              hostname: i.hostname,
              owner_user_id: i.owner_user_id,
              artifact_id: p.artifact_id,
              target_path: p.target_path,
              state: p.state,
              preview_sha256: p.preview_sha256,
              unified_diff: p.unified_diff,
              base_content_sha256: p.base_content_sha256,
              inserted_at: p.inserted_at
            }
        )

      latest_artifacts = format_bundle_artifacts(latest_manifest, approvals)

      {:ok,
       %{
         "team_id" => team_id,
         "instances" => Enum.map(instances, &format_instance(&1, rev_map, online_ids)),
         "revisions" => Enum.map(revisions, &format_bundle_revision/1),
         "current_bundle" => latest && Map.put(format_bundle_revision(latest), "artifacts", latest_artifacts),
         "pending_approvals" => Enum.filter(latest_artifacts, &(&1["executable"] and &1["approval_state"] == "pending")),
         "merge_proposals" =>
           Enum.map(proposals, fn p ->
             %{
               "proposal_id" => p.proposal_id,
               "instance_id" => UUID.string(p.instance_id),
               "hostname" => p.hostname,
               "owner_user_id" => UUID.string(p.owner_user_id),
               "artifact_id" => p.artifact_id,
               "target_path" => p.target_path,
               "state" => p.state,
               "preview_sha256" => p.preview_sha256,
               "unified_diff" => p.unified_diff,
               "base_content_sha256" => p.base_content_sha256,
               "created_at" => Params.iso8601(p.inserted_at)
             }
           end)
       }}
    end
  end

  def fleet_overview(_credential), do: {:error, :forbidden}

  defp live_presence_instance_ids(team_id) do
    ("fleet:" <> team_id)
    |> Presence.list()
    |> Map.keys()
    |> MapSet.new()
  rescue
    _ -> MapSet.new()
  end

  defp format_instance(row, rev_map, online_ids) do
    drift = row.drift || %{}
    drift_count = Enum.reduce(@drift_keys, 0, fn k, acc -> acc + length(drift[k] || []) end)
    rev_id = UUID.string(row.bundle_revision_id)
    inst_id = UUID.string(row.id)
    presence_online = MapSet.member?(online_ids, inst_id)

    # P2-05: Presence is strictly advisory (`online` vs `disconnected`);
    # enrollment `status == "active"` NEVER implies live daemon connectivity.
    presence_state =
      cond do
        presence_online -> "online"
        not is_nil(row.reported_at) -> "disconnected"
        true -> "unknown"
      end

    %{
      "instance_id" => inst_id,
      "owner_user_id" => UUID.string(row.owner_user_id),
      "member_name" => row.member_name || "Member",
      "instance_kind" => row.instance_kind,
      "hostname" => row.hostname,
      "os" => row.os,
      "arch" => row.arch,
      "status" => row.status,
      "online" => presence_online,
      "presence_state" => presence_state,
      "bundle_revision_id" => rev_id,
      "bundle_revision" => Map.get(rev_map, rev_id),
      "manifest_sha256" => row.manifest_sha256,
      "drift_count" => drift_count,
      "drift" => drift,
      "provenance" => normalize_provenance(row.provenance),
      "harnesses" => normalize_harnesses(row.harnesses),
      "reported_at" => Params.iso8601(row.reported_at)
    }
  end

  # P2-05: Heartbeats accepted without optional `provenance` store `%{}` in `entries`;
  # always normalize non-list values to `[]` so the Valibot fleet decoder never rejects.
  defp normalize_provenance(%{"entries" => entries}) when is_list(entries), do: entries
  defp normalize_provenance(_), do: []

  defp normalize_harnesses(%{"reports" => reports}) when is_list(reports), do: reports
  defp normalize_harnesses(_), do: []

  defp format_bundle_revision(row) do
    %{
      "revision_id" => UUID.string(row.id),
      "revision" => row.revision,
      "manifest_sha256" => row.manifest_sha256,
      "git_commit_oid" => row.bundle_oid || "",
      "origin" => row.origin,
      "note" => row.note,
      "executable_change" => row.executable_change == true,
      "approved_by_name" => row.approved_by_name,
      "approved_at" => Params.iso8601(row.approved_at),
      "inserted_at" => Params.iso8601(row.inserted_at)
    }
  end

  defp format_bundle_artifacts(nil, _approvals), do: []

  defp format_bundle_artifacts(manifest, approvals) do
    Enum.map((manifest || %{})["artifacts"] || [], fn a ->
      # P1-07: Classify every artifact with the EXACT canonical publication classifier.
      # Never check nonexistent `executable_skill`, never assume every `mcp_server` is
      # executable, and never conflate "not required" with "approved".
      executable = HarnessArtifacts.artifact_executable_from_wire?(a)
      has_approval = MapSet.member?(approvals, {a["id"], a["content_sha256"]})

      approval_state =
        cond do
          not executable -> "not_required"
          has_approval -> "approved"
          true -> "pending"
        end

      %{
        "id" => a["id"],
        "kind" => a["kind"] || "skill",
        "scope" => a["scope"] || "team",
        "target_path" => a["target_path"] || "",
        "content_sha256" => a["content_sha256"] || "",
        "executable" => executable,
        "approved" => executable and has_approval,
        "approval_state" => approval_state
      }
    end)
  end
end
