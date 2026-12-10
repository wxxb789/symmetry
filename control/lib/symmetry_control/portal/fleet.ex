defmodule SymmetryControl.Portal.Fleet do
  @moduledoc """
  Portal read projection for Instances, CLI capability matrices, Harness Bundle
  revision history, executable artifact approvals, and mixed-config merge proposals.
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Archive.Scope
  alias SymmetryControl.Portal
  alias SymmetryControl.Repo

  @drift_keys ~w(missing modified untracked pending_approval merge_required)

  @spec fleet_overview(Credential.t()) :: {:ok, map()} | {:error, :forbidden}
  def fleet_overview(%Credential{kind: :user_session} = credential) do
    with {:ok, team_id} <- Scope.team_id(credential) do
      team_bin = Ecto.UUID.dump!(team_id)

      instances =
        Repo.all(
          from i in "instances",
            join: u in "users",
            on: u.id == i.owner_user_id,
            left_join: s in "instance_harness_status",
            on: s.instance_id == i.id,
            where: u.team_id == ^team_bin and is_nil(i.revoked_at),
            order_by: [asc: u.display_name, asc: i.hostname],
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
              manifest: r.manifest,
              approved_by_name: u.display_name,
              approved_at: r.approved_at,
              inserted_at: r.inserted_at
            }
        )

      rev_map = Map.new(revisions, fn r -> {Portal.uuid_str(r.id), r.revision} end)

      approvals =
        Repo.all(
          from a in "harness_artifact_approvals",
            where: a.team_id == ^team_bin and is_nil(a.revoked_at),
            select: %{artifact_id: a.artifact_id, content_sha256: a.content_sha256}
        )
        |> MapSet.new(fn a -> {a.artifact_id, a.content_sha256} end)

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

      latest = List.first(revisions)
      latest_artifacts = format_bundle_artifacts(latest, approvals)

      {:ok,
       %{
         "instances" => Enum.map(instances, &format_instance(&1, rev_map)),
         "revisions" => Enum.map(revisions, &format_bundle_revision/1),
         "current_bundle" => latest && Map.put(format_bundle_revision(latest), "artifacts", latest_artifacts),
         "pending_approvals" => Enum.filter(latest_artifacts, &(&1["executable"] and not &1["approved"])),
         "merge_proposals" =>
           Enum.map(proposals, fn p ->
             %{
               "proposal_id" => p.proposal_id,
               "instance_id" => Portal.uuid_str(p.instance_id),
               "hostname" => p.hostname,
               "owner_user_id" => Portal.uuid_str(p.owner_user_id),
               "artifact_id" => p.artifact_id,
               "target_path" => p.target_path,
               "state" => p.state,
               "preview_sha256" => p.preview_sha256,
               "unified_diff" => p.unified_diff,
               "base_content_sha256" => p.base_content_sha256,
               "created_at" => Portal.iso(p.inserted_at)
             }
           end)
       }}
    end
  end

  def fleet_overview(_credential), do: {:error, :forbidden}

  defp format_instance(row, rev_map) do
    drift = row.drift || %{}
    drift_count = Enum.reduce(@drift_keys, 0, fn k, acc -> acc + length(drift[k] || []) end)
    rev_id = Portal.uuid_str(row.bundle_revision_id)

    %{
      "instance_id" => Portal.uuid_str(row.id),
      "owner_user_id" => Portal.uuid_str(row.owner_user_id),
      "member_name" => row.member_name || "Member",
      "instance_kind" => row.instance_kind,
      "hostname" => row.hostname,
      "os" => row.os,
      "arch" => row.arch,
      "status" => row.status,
      "online" => row.status == "active",
      "bundle_revision_id" => rev_id,
      "bundle_revision" => Map.get(rev_map, rev_id),
      "manifest_sha256" => row.manifest_sha256,
      "drift_count" => drift_count,
      "drift" => drift,
      "provenance" => (row.provenance || %{})["entries"] || [],
      "harnesses" => (row.harnesses || %{})["reports"] || [],
      "reported_at" => Portal.iso(row.reported_at)
    }
  end

  defp format_bundle_revision(row) do
    %{
      "revision_id" => Portal.uuid_str(row.id),
      "revision" => row.revision,
      "manifest_sha256" => row.manifest_sha256,
      "git_commit_oid" => row.bundle_oid || "",
      "origin" => row.origin,
      "note" => row.note,
      "executable_change" => row.executable_change == true,
      "approved_by_name" => row.approved_by_name,
      "approved_at" => Portal.iso(row.approved_at),
      "inserted_at" => Portal.iso(row.inserted_at)
    }
  end

  defp format_bundle_artifacts(nil, _approvals), do: []

  defp format_bundle_artifacts(rev, approvals) do
    ((rev.manifest || %{})["artifacts"] || [])
    |> Enum.map(fn a ->
      executable = a["executable"] == true or a["kind"] in ["executable_skill", "mcp_server"]
      approved = not executable or MapSet.member?(approvals, {a["id"], a["content_sha256"]})

      %{
        "id" => a["id"],
        "kind" => a["kind"] || "skill",
        "scope" => a["scope"] || "team",
        "target_path" => a["target_path"] || "",
        "content_sha256" => a["content_sha256"] || "",
        "executable" => executable,
        "approved" => approved
      }
    end)
  end
end
