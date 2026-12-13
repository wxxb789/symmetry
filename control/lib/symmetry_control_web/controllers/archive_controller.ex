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
  alias SymmetryControlWeb.Protocol
  alias SymmetryControlWeb.WireErrors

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
    case Protocol.decode(conn) do
      {:ok, body} ->
        case Quarantine.quarantine(conn.assigns.credential, body) do
          {:ok, result} -> json(conn, result)
          {:error, :forbidden} -> WireErrors.error(conn, :forbidden)
          {:error, :project_not_found} -> WireErrors.error(conn, :project_not_found)
          {:error, _reason} -> WireErrors.error(conn, :quarantine_rejected)
        end

      {:error, code, message} ->
        malformed(conn, code, message)
    end
  end

  def search(conn, _params) do
    case Protocol.decode(conn) do
      {:ok, body} ->
        case Recall.search(conn.assigns.credential, body["scope"] || "turns", body) do
          {:ok, result} -> json(conn, result)
          {:error, %{status: status, code: code}} -> WireErrors.error(conn, code, status: status)
        end

      {:error, code, message} ->
        malformed(conn, code, message)
    end
  end

  def dream(conn, %{"project_id" => project_id}) do
    if project_allowed?(conn.assigns.credential, project_id) do
      case Dreaming.enqueue(project_id) do
        {:ok, job} -> conn |> put_status(:accepted) |> json(%{"job_id" => job.id, "project_id" => project_id})
        {:error, _reason} -> WireErrors.error(conn, :dream_enqueue_failed)
      end
    else
      WireErrors.error(conn, :project_not_found)
    end
  end

  def approve(conn, %{"revision_id" => revision_id}) do
    case Protocol.decode_optional(conn) do
      {:ok, decoded} ->
        respond_lifecycle(
          conn,
          Lifecycle.approve(conn.assigns.credential, revision_id, Map.put(decoded, :require_cas, true))
        )

      {:error, code, message} ->
        malformed(conn, code, message)
    end
  end

  def reject(conn, %{"revision_id" => revision_id}) do
    case Protocol.decode_optional(conn) do
      {:ok, decoded} ->
        respond_lifecycle(
          conn,
          Lifecycle.reject(conn.assigns.credential, revision_id, Map.put(decoded, :require_cas, true))
        )

      {:error, code, message} ->
        malformed(conn, code, message)
    end
  end

  def supersede(conn, %{"note_id" => note_id}) do
    with {:ok, decoded} <- Protocol.decode(conn),
         by_note_id when is_binary(by_note_id) <- decoded["by_note_id"] do
      respond_lifecycle(
        conn,
        Lifecycle.supersede(conn.assigns.credential, note_id, by_note_id, Map.put(decoded, :require_cas, true))
      )
    else
      {:error, code, message} -> malformed(conn, code, message)
      _ -> WireErrors.invalid_fields(conn, %{"by_note_id" => "invalid_request"})
    end
  end

  def edit(conn, %{"note_id" => note_id}) do
    case Protocol.decode(conn) do
      {:ok, decoded} ->
        respond_lifecycle(
          conn,
          Lifecycle.edit(conn.assigns.credential, note_id, Map.put(decoded, :require_cas, true))
        )

      {:error, code, message} ->
        malformed(conn, code, message)
    end
  end

  def memory_notes(conn, _params) do
    case Lifecycle.list(conn.assigns.credential) do
      {:ok, notes} -> json(conn, %{"notes" => notes})
      {:error, :forbidden} -> WireErrors.error(conn, :forbidden)
    end
  end

  defp respond_lifecycle(conn, {:ok, result}), do: json(conn, result)
  defp respond_lifecycle(conn, {:error, :forbidden}), do: WireErrors.error(conn, :not_found)
  defp respond_lifecycle(conn, {:error, reason}) when is_atom(reason), do: WireErrors.error(conn, reason)

  defp ingest_error(conn, :not_instance), do: WireErrors.error(conn, :unauthorized_credential_class)
  defp ingest_error(conn, :instance_mismatch), do: WireErrors.error(conn, :instance_mismatch)
  defp ingest_error(conn, reason) when is_atom(reason), do: WireErrors.error(conn, reason)
  defp ingest_error(conn, _reason), do: WireErrors.error(conn, :ingest_rejected)

  defp project_allowed?(credential, project_id) do
    case Scope.team_id(credential) do
      {:ok, team_id} -> project_id in Scope.project_ids(team_id)
      _ -> false
    end
  end

  defp malformed(conn, code, message) do
    WireErrors.error(conn, Protocol.malformed_code(code),
      status: 400,
      context: %{class: to_string(code)},
      detail: message
    )
  end
end
