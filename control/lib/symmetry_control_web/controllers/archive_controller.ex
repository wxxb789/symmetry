defmodule SymmetryControlWeb.ArchiveController do
  use SymmetryControlWeb, :controller

  alias SymmetryControl.Archive.Dreaming
  alias SymmetryControl.Archive.Dreaming.Lifecycle
  alias SymmetryControl.Archive.Ingest
  alias SymmetryControl.Archive.Quarantine
  alias SymmetryControl.Archive.Recall
  alias SymmetryControl.Archive.Scope
  alias SymmetryControl.Archive.Wire
  alias SymmetryControl.Settings
  alias SymmetryControlWeb.ContractRequest

  def ingest(conn, _params) do
    encoding = List.first(get_req_header(conn, "content-encoding"))
    raw = conn.assigns[:raw_body] || ""

    case Wire.decode_ingest(raw, encoding, Settings.contracts_dir()) do
      {:ok, body} ->
        case Ingest.ingest(conn.assigns.credential, body) do
          {:ok, response} -> json(conn, response)
          {:error, reason} -> ingest_error(conn, reason)
        end

      {:error, failure} ->
        conn
        |> put_status(failure.status)
        |> json(%{"error" => failure.code, "detail" => failure.detail})
    end
  end

  def quarantine(conn, _params) do
    case ContractRequest.decode(conn, :archive_quarantine_request) do
      {:ok, body} ->
        case Quarantine.quarantine(conn.assigns.credential, body) do
          {:ok, result} -> json(conn, result)
          {:error, :forbidden} -> error(conn, :forbidden, "forbidden")
          {:error, :project_not_found} -> error(conn, :not_found, "project_not_found")
          {:error, _} -> error(conn, :unprocessable_entity, "quarantine_rejected")
        end

      {:error, code, message} ->
        ContractRequest.malformed(conn, code, message)
    end
  end

  def search(conn, _params) do
    case ContractRequest.decode(conn, :archive_search_request) do
      {:ok, body} ->
        case Recall.search(conn.assigns.credential, body["scope"] || "turns", body) do
          {:ok, result} -> json(conn, result)
          {:error, %{status: status, code: code}} -> error(conn, status, code)
        end

      {:error, code, message} ->
        ContractRequest.malformed(conn, code, message)
    end
  end

  def dream(conn, %{"project_id" => project_id}) do
    if project_allowed?(conn.assigns.credential, project_id) do
      case Dreaming.enqueue(project_id) do
        {:ok, job} -> conn |> put_status(:accepted) |> json(%{"job_id" => job.id, "project_id" => project_id})
        {:error, _reason} -> error(conn, :unprocessable_entity, "dream_enqueue_failed")
      end
    else
      error(conn, :not_found, "project_not_found")
    end
  end

  def approve(conn, %{"revision_id" => revision_id}) do
    case decode_optional_map(conn) do
      {:ok, decoded} ->
        respond_lifecycle(
          conn,
          Lifecycle.approve(conn.assigns.credential, revision_id, Map.put(decoded, :require_cas, true))
        )

      {:error, code, message} ->
        ContractRequest.malformed(conn, code, message)
    end
  end

  def reject(conn, %{"revision_id" => revision_id}) do
    case decode_optional_map(conn) do
      {:ok, decoded} ->
        respond_lifecycle(
          conn,
          Lifecycle.reject(conn.assigns.credential, revision_id, Map.put(decoded, :require_cas, true))
        )

      {:error, code, message} ->
        ContractRequest.malformed(conn, code, message)
    end
  end

  def supersede(conn, %{"note_id" => note_id}) do
    with {:ok, decoded} <- ContractRequest.decode_map(conn),
         by_note_id when is_binary(by_note_id) <- decoded["by_note_id"] do
      respond_lifecycle(
        conn,
        Lifecycle.supersede(conn.assigns.credential, note_id, by_note_id, Map.put(decoded, :require_cas, true))
      )
    else
      {:error, code, message} -> ContractRequest.malformed(conn, code, message)
      _ -> error(conn, :bad_request, "invalid_request")
    end
  end

  def edit(conn, %{"note_id" => note_id}) do
    case ContractRequest.decode_map(conn) do
      {:ok, decoded} when is_map(decoded) ->
        respond_lifecycle(
          conn,
          Lifecycle.edit(conn.assigns.credential, note_id, Map.put(decoded, :require_cas, true))
        )

      {:error, code, message} ->
        ContractRequest.malformed(conn, code, message)
    end
  end

  def memory_notes(conn, _params) do
    case Lifecycle.list(conn.assigns.credential) do
      {:ok, notes} -> json(conn, %{"notes" => notes})
      {:error, :forbidden} -> error(conn, :forbidden, "forbidden")
    end
  end

  defp respond_lifecycle(conn, {:ok, result}), do: json(conn, result)
  defp respond_lifecycle(conn, {:error, :forbidden}), do: error(conn, :not_found, "not_found")
  defp respond_lifecycle(conn, {:error, :not_found}), do: error(conn, :not_found, "not_found")
  defp respond_lifecycle(conn, {:error, :revision_quarantined}), do: error(conn, :conflict, "revision_quarantined")
  defp respond_lifecycle(conn, {:error, :revision_rejected}), do: error(conn, :conflict, "revision_rejected")
  defp respond_lifecycle(conn, {:error, :revision_superseded}), do: error(conn, :conflict, "revision_superseded")
  defp respond_lifecycle(conn, {:error, :version_conflict}), do: error(conn, :conflict, "version_conflict")
  defp respond_lifecycle(conn, {:error, :disposition_conflict}), do: error(conn, :conflict, "disposition_conflict")
  defp respond_lifecycle(conn, {:error, reason}), do: error(conn, :unprocessable_entity, Atom.to_string(reason))

  defp decode_optional_map(conn) do
    raw = conn.assigns[:raw_body] || ""

    if String.trim(raw) == "" do
      {:ok, %{}}
    else
      ContractRequest.decode_map(conn)
    end
  end

  defp ingest_error(conn, :instance_mismatch), do: error(conn, :forbidden, "instance_mismatch")
  defp ingest_error(conn, :not_instance), do: error(conn, :forbidden, "unauthorized_credential_class")
  defp ingest_error(conn, :project_unresolved), do: error(conn, :unprocessable_entity, "project_unresolved")
  defp ingest_error(conn, :project_mismatch), do: error(conn, :conflict, "project_mismatch")
  defp ingest_error(conn, :run_project_mismatch), do: error(conn, :unprocessable_entity, "run_project_mismatch")
  defp ingest_error(conn, :batch_id_conflict), do: error(conn, :conflict, "batch_id_conflict")
  defp ingest_error(conn, :batch_id_required), do: error(conn, :unprocessable_entity, "batch_id_required")
  defp ingest_error(conn, :incarnation_overflow), do: error(conn, :conflict, "incarnation_overflow")

  defp ingest_error(conn, :structured_payload_too_large),
    do: error(conn, :unprocessable_entity, "structured_payload_too_large")

  defp ingest_error(conn, :invalid_timestamp), do: error(conn, :unprocessable_entity, "invalid_timestamp")
  defp ingest_error(conn, :invalid_digest), do: error(conn, :unprocessable_entity, "invalid_digest")
  defp ingest_error(conn, :invalid_turn), do: error(conn, :unprocessable_entity, "invalid_turn")
  defp ingest_error(conn, _reason), do: error(conn, :unprocessable_entity, "ingest_rejected")

  defp project_allowed?(credential, project_id) do
    case Scope.team_id(credential) do
      {:ok, team_id} -> project_id in Scope.project_ids(team_id)
      _ -> false
    end
  end

  defp error(conn, status, code) do
    conn |> put_status(status) |> json(%{"error" => code})
  end
end
