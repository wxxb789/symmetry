defmodule SymmetryControlWeb.GddController do
  @moduledoc false

  use SymmetryControlWeb, :controller

  alias SymmetryControl.Gdd
  alias SymmetryControlWeb.Protocol
  alias SymmetryControlWeb.WireErrors

  def pending(conn, params) do
    limit = positive_limit(params)

    mode = if Map.get(params, "all") == "true", do: :all, else: :reconcilable_publish

    intents =
      conn.assigns.credential.instance_id
      |> Gdd.list_intents_for_instance(limit: limit, mode: mode)
      |> Enum.map(&serialize_intent/1)

    Protocol.json(conn, :ok, %{"intents" => intents})
  end

  def stage_requests(conn, params) do
    requests =
      Gdd.list_stage_requests_for_instance(conn.assigns.credential.instance_id, limit: positive_limit(params))

    Protocol.json(conn, :ok, %{"requests" => requests})
  end

  def freeze_subject(conn, %{"run_id" => run_id}) do
    with {:ok, body} <- Protocol.decode(conn),
         {:ok, result} <-
           Gdd.freeze_run_subject(
             run_id,
             conn.assigns.credential.instance_id,
             body["subject_commit_oid"],
             %{
               claim_id: body["claim_id"],
               generation: body["generation"],
               runtime_epoch: body["runtime_epoch"]
             },
             credential: conn.assigns.credential
           ) do
      Protocol.json(conn, :ok, result)
    else
      {:error, code, message} -> WireErrors.malformed(conn, code, message)
      {:error, reason} -> WireErrors.error(conn, reason)
    end
  end

  def create(conn, _params) do
    with {:ok, body} <- Protocol.decode(conn),
         {:ok, intent, outcome} <- Gdd.create_intent(body, conn.assigns.credential) do
      Protocol.json(
        conn,
        if(outcome == :created, do: :created, else: :ok),
        Map.put(serialize_intent(intent), "outcome", outcome_string(outcome))
      )
    else
      {:error, code, message} -> WireErrors.malformed(conn, code, message)
      {:error, reason} -> WireErrors.error(conn, reason)
    end
  end

  def admit(conn, %{"intent_id" => intent_id}) do
    with {:ok, body} <- Protocol.decode(conn),
         {:ok, intent, disposition} <-
           Gdd.admit_intent(
             intent_id,
             conn.assigns.credential.instance_id,
             body["run_id"],
             fence: %{
               claim_id: body["claim_id"],
               generation: body["generation"],
               runtime_epoch: body["runtime_epoch"]
             },
             credential: conn.assigns.credential
           ) do
      admission_disposition =
        if disposition == :replay_readback_only, do: "replay_readback_only", else: "fresh"

      Protocol.json(
        conn,
        :ok,
        Map.put(serialize_intent(intent), "admission_disposition", admission_disposition)
      )
    else
      {:error, code, message} -> WireErrors.malformed(conn, code, message)
      {:error, reason} -> WireErrors.error(conn, reason)
    end
  end

  def reconcile(conn, %{"intent_id" => intent_id}) do
    case Protocol.decode(conn) do
      {:ok, body} ->
        case Gdd.reconcile_intent(
               intent_id,
               conn.assigns.credential.instance_id,
               body["state"],
               body["remote_receipt"],
               envelope: body
             ) do
          {:ok, intent, outcome} ->
            Protocol.json(conn, :ok, Map.put(serialize_intent(intent), "outcome", outcome_string(outcome)))

          {:error, reason} ->
            WireErrors.error(conn, reason)
        end

      {:error, code, message} ->
        WireErrors.malformed(conn, code, message)
    end
  end

  def grant_confirmation(conn, %{"task_id" => task_id}) do
    with {:ok, body} <- Protocol.decode(conn),
         {:ok, grant} <- Gdd.grant_human_confirmation(task_id, conn.assigns.credential, body) do
      Protocol.json(conn, :created, grant)
    else
      {:error, code, message} -> WireErrors.malformed(conn, code, message)
      {:error, reason} -> WireErrors.error(conn, reason)
    end
  end

  defp positive_limit(params) do
    case Integer.parse(to_string(Map.get(params, "limit", "20"))) do
      {n, ""} when n >= 1 and n <= 100 -> n
      _other -> 20
    end
  end

  defp outcome_string(:created), do: "created"
  defp outcome_string(:replayed), do: "replayed"
  defp outcome_string(:accepted), do: "accepted"

  defp serialize_intent(intent) do
    %{
      "id" => intent.id,
      "schema_version" => "symmetry.v2.gdd_stage_intent",
      "task_id" => intent.task_id,
      "mode_generation" => intent.mode_generation,
      "stage" => intent.stage,
      "subject_commit_oid" => intent.subject_commit_oid,
      "contract_rev" => intent.contract_rev,
      "check_policy_sha256" => Base.encode16(intent.check_policy_sha256, case: :lower),
      "bundle_revision_id" => intent.bundle_revision_id,
      "admitted_instance_id" => intent.admitted_instance_id,
      "admitted_run_id" => intent.admitted_run_id,
      "action_key" => intent.action_key,
      "destination" => Map.get(intent, :destination),
      "human_grant" => Map.get(intent, :human_grant),
      "isolated_vcs_custody_verified" => Map.get(intent, :isolated_vcs_custody_verified, false),
      "isolated_vcs_provider" => Map.get(intent, :isolated_vcs_provider),
      "isolated_vcs_principal" => Map.get(intent, :isolated_vcs_principal),
      "isolated_vcs_credential_fingerprint" => Map.get(intent, :isolated_vcs_credential_fingerprint),
      "state" => intent.state,
      "remote_receipt" => intent.remote_receipt
    }
  end
end
