defmodule SymmetryControlWeb.GddController do
  @moduledoc false

  use SymmetryControlWeb, :controller

  alias SymmetryControl.Gdd
  alias SymmetryControlWeb.ContractRequest
  alias SymmetryControlWeb.WorkroomError

  def pending(conn, params) do
    limit =
      case Integer.parse(to_string(Map.get(params, "limit", "20"))) do
        {n, ""} when n >= 1 and n <= 100 -> n
        _other -> 20
      end

    mode = if Map.get(params, "all") == "true", do: :all, else: :reconcilable_publish

    intents =
      conn.assigns.credential.instance_id
      |> Gdd.list_intents_for_instance(limit: limit, mode: mode)
      |> Enum.map(&serialize_intent/1)

    conn |> put_status(:ok) |> json(%{"intents" => intents})
  end

  def stage_requests(conn, params) do
    limit =
      case Integer.parse(to_string(Map.get(params, "limit", "20"))) do
        {n, ""} when n >= 1 and n <= 100 -> n
        _other -> 20
      end

    requests =
      Gdd.list_stage_requests_for_instance(conn.assigns.credential.instance_id, limit: limit)

    conn |> put_status(:ok) |> json(%{"requests" => requests})
  end

  def freeze_subject(conn, %{"run_id" => run_id}) do
    with {:ok, body} <- ContractRequest.decode_map(conn),
         {:ok, result} <-
           Gdd.freeze_run_subject(run_id, conn.assigns.credential.instance_id, body["subject_commit_oid"]) do
      conn |> put_status(:ok) |> json(result)
    else
      {:error, code, message} -> ContractRequest.malformed(conn, code, message)
      {:error, reason} -> WorkroomError.error(conn, reason)
    end
  end

  def create(conn, _params) do
    with {:ok, body} <- ContractRequest.decode(conn, :gdd_intent_create),
         {:ok, intent, outcome} <- Gdd.create_intent(body, conn.assigns.credential) do
      conn
      |> put_status(if(outcome == :created, do: :created, else: :ok))
      |> json(Map.put(serialize_intent(intent), "outcome", Atom.to_string(outcome)))
    else
      {:error, code, message} -> ContractRequest.malformed(conn, code, message)
      {:error, reason} -> WorkroomError.error(conn, reason)
    end
  end

  def admit(conn, %{"intent_id" => intent_id}) do
    with {:ok, body} <- ContractRequest.decode(conn, :gdd_intent_admit),
         {:ok, intent, disposition} <-
           Gdd.admit_intent(intent_id, conn.assigns.credential.instance_id, body["run_id"]) do
      admission_disposition =
        if disposition == :replay_readback_only, do: "replay_readback_only", else: "fresh"

      conn
      |> put_status(:ok)
      |> json(Map.put(serialize_intent(intent), "admission_disposition", admission_disposition))
    else
      {:error, code, message} -> ContractRequest.malformed(conn, code, message)
      {:error, reason} -> WorkroomError.error(conn, reason)
    end
  end

  def reconcile(conn, %{"intent_id" => intent_id}) do
    case ContractRequest.decode(conn, :gdd_publication_result) do
      {:ok, body} ->
        case Gdd.reconcile_intent(
               intent_id,
               conn.assigns.credential.instance_id,
               body["state"],
               body["remote_receipt"],
               envelope: body
             ) do
          {:ok, intent, outcome} ->
            conn
            |> put_status(:ok)
            |> json(Map.put(serialize_intent(intent), "outcome", Atom.to_string(outcome)))

          {:error, reason} ->
            WorkroomError.error(conn, reason)
        end

      {:error, code, message} ->
        ContractRequest.malformed(conn, code, message)
    end
  end

  def grant_confirmation(conn, %{"task_id" => task_id}) do
    with {:ok, body} <- ContractRequest.decode_map(conn),
         {:ok, grant} <- Gdd.grant_human_confirmation(task_id, conn.assigns.credential, body) do
      conn |> put_status(:created) |> json(grant)
    else
      {:error, code, message} -> ContractRequest.malformed(conn, code, message)
      {:error, reason} -> WorkroomError.error(conn, reason)
    end
  end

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
