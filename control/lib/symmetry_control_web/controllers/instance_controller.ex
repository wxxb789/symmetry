defmodule SymmetryControlWeb.InstanceController do
  use SymmetryControlWeb, :controller

  alias SymmetryControl.Accounts
  alias SymmetryControlWeb.ContractRequest

  def enroll(conn, _params) do
    case ContractRequest.decode(conn, :enroll_request) do
      {:ok, attrs} ->
        params = %{
          instance_kind: attrs["instance_kind"],
          hostname: attrs["hostname"],
          os: attrs["os"],
          arch: attrs["arch"],
          machine_fingerprint: attrs["machine_fingerprint"]
        }

        case Accounts.enroll_instance(attrs["access_token"], params) do
          {:ok, %{instance: instance, token: token}} ->
            conn
            |> put_status(:created)
            |> json(%{
              "schema_version" => "symmetry.v2.enroll_response",
              "instance_id" => instance.id,
              "instance_token" => token,
              "token_expires_at" => DateTime.to_iso8601(instance.token_expires_at)
            })

          {:error, {:entra, reason}} ->
            enrollment_error(conn, reason)

          {:error, _reason} ->
            conn
            |> put_status(:unauthorized)
            |> json(%{"error" => "invalid_enrollment_token_class"})
        end

      {:error, code, message} ->
        ContractRequest.malformed(conn, code, message)
    end
  end

  def revoke(conn, %{"instance_id" => instance_id}) do
    credential = conn.assigns.credential

    case Accounts.revoke_instance(instance_id, credential.user_id) do
      :ok -> send_resp(conn, :no_content, "")
      {:error, :not_found} -> conn |> put_status(:not_found) |> json(%{"error" => "instance_not_found"})
    end
  end

  defp enrollment_error(conn, reason) when reason in [:group_claim_unresolved, :group_required] do
    conn
    |> put_status(:forbidden)
    |> json(%{"error" => Atom.to_string(reason)})
  end

  defp enrollment_error(conn, reason) do
    conn
    |> put_status(:unauthorized)
    |> json(%{"error" => "invalid_enrollment_token_class", "code" => Atom.to_string(reason)})
  end
end
