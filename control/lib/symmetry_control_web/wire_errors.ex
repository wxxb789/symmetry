defmodule SymmetryControlWeb.WireErrors do
  @moduledoc false

  import Plug.Conn

  alias SymmetryControl.Accounts.Credential

  @doc "Authorizes an instance token bound to the exact path instance_id."
  def authorize_instance(%{assigns: %{credential: %Credential{kind: :instance_token, instance_id: bound}}}, instance_id) do
    if bound == instance_id, do: :ok, else: {:error, :instance_mismatch}
  end

  def authorize_instance(_conn, _instance_id), do: {:error, :unauthorized}

  @doc "Maps a domain rejection to its stable HTTP status and wire code."
  def respond(conn, reason) do
    {status, code} = classify(reason)

    conn
    |> put_status(status)
    |> Phoenix.Controller.json(%{"error" => code})
  end

  defp classify(:unauthorized), do: {403, "unauthorized"}
  defp classify(:instance_mismatch), do: {403, "instance_credential_mismatch"}
  defp classify(:user_not_found), do: {403, "unauthorized"}
  defp classify(:instance_not_found), do: {404, "instance_not_found"}
  defp classify(:worktree_not_found), do: {404, "worktree_not_found"}
  defp classify(:worktree_not_registered), do: {404, "worktree_not_registered"}
  defp classify(:run_not_found), do: {404, "run_not_found"}
  defp classify(:harness_status_missing), do: {404, "harness_status_missing"}
  defp classify(:proposal_not_found), do: {404, "merge_proposal_not_found"}
  defp classify(:worktree_identity_conflict), do: {409, "worktree_identity_conflict"}
  defp classify(:worktree_claim_conflict), do: {409, "worktree_claim_conflict"}
  defp classify(:run_not_active), do: {409, "run_not_active"}
  defp classify(:proposal_already_decided), do: {409, "merge_proposal_already_decided"}
  defp classify(:harness_bundle_missing), do: {409, "harness_bundle_missing"}
  defp classify(:artifact_not_in_bundle), do: {409, "artifact_not_in_bundle"}
  defp classify(:executable_change_unacknowledged), do: {409, "executable_config_change_unacknowledged"}
  defp classify(:duplicate_artifact_id), do: {422, "duplicate_artifact_id"}
  defp classify(:unsafe_target_path), do: {422, "unsafe_target_path"}
  defp classify(:invalid_artifacts), do: {422, "invalid_artifacts"}
  defp classify(:consent_required), do: {422, "consent_required"}
  defp classify(_other), do: {422, "unprocessable"}
end
