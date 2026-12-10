defmodule SymmetryControlWeb.InstanceController do
  use SymmetryControlWeb, :controller

  alias SymmetryControl.Accounts
  alias SymmetryControlWeb.ContractRequest

  def enroll(conn, _params) do
    case ContractRequest.decode(conn, :enroll_request) do
      {:ok, attrs} -> respond(conn, Accounts.enroll_instance(attrs["access_token"], instance_attrs(attrs)))
      {:error, code, message} -> ContractRequest.malformed(conn, code, message)
    end
  end

  def re_enroll(conn, %{"instance_id" => instance_id}) do
    case ContractRequest.decode(conn, :enroll_request) do
      {:ok, attrs} ->
        respond(conn, Accounts.re_enroll_instance(instance_id, attrs["access_token"], instance_attrs(attrs)))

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

  def authorize_poster(conn, %{"instance_id" => instance_id}) do
    credential = conn.assigns.credential

    with {:ok, body} <- ContractRequest.decode_map(conn),
         {:ok, instance} <-
           Accounts.authorize_dedicated_poster(instance_id, credential.user_id, %{
             provider: body["provider"],
             actor: body["actor"],
             enabled: Map.get(body, "enabled", true)
           }) do
      conn
      |> put_status(:ok)
      |> json(%{
        "instance_id" => instance.id,
        "dedicated_poster" => instance.dedicated_poster,
        "poster_provider" => instance.poster_provider,
        "poster_actor" => instance.poster_actor
      })
    else
      {:error, code, message} -> ContractRequest.malformed(conn, code, message)
      {:error, :not_found} -> conn |> put_status(:not_found) |> json(%{"error" => "instance_not_found"})
      {:error, reason} -> conn |> put_status(:unprocessable_entity) |> json(%{"error" => Atom.to_string(reason)})
    end
  end

  def attest_vcs_custody(conn, %{"instance_id" => instance_id}) do
    credential = conn.assigns.credential

    with {:ok, body} <- ContractRequest.decode_map(conn),
         verified when is_boolean(verified) <- Map.get(body, "isolated_vcs_custody_verified", true),
         {:ok, instance} <-
           Accounts.attest_isolated_vcs_custody(instance_id, credential.user_id, %{
             verified: verified,
             provider: body["provider"] || body["isolated_vcs_provider"],
             principal: body["principal"] || body["isolated_vcs_principal"],
             credential_fingerprint: body["credential_fingerprint"] || body["isolated_vcs_credential_fingerprint"]
           }) do
      conn
      |> put_status(:ok)
      |> json(%{
        "instance_id" => instance.id,
        "isolated_vcs_custody_verified" => instance.isolated_vcs_custody_verified,
        "isolated_vcs_provider" => instance.isolated_vcs_provider,
        "isolated_vcs_principal" => instance.isolated_vcs_principal,
        "isolated_vcs_credential_fingerprint" => instance.isolated_vcs_credential_fingerprint
      })
    else
      {:error, code, message} -> ContractRequest.malformed(conn, code, message)
      {:error, :not_found} -> conn |> put_status(:not_found) |> json(%{"error" => "instance_not_found"})
      {:error, reason} -> conn |> put_status(:unprocessable_entity) |> json(%{"error" => Atom.to_string(reason)})
      _other -> ContractRequest.malformed(conn, :invalid_body, "isolated_vcs_custody_verified must be boolean")
    end
  end

  defp instance_attrs(attrs) do
    %{
      instance_kind: attrs["instance_kind"],
      hostname: attrs["hostname"],
      os: attrs["os"],
      arch: attrs["arch"],
      machine_fingerprint: attrs["machine_fingerprint"]
    }
  end

  defp respond(conn, {:ok, %{instance: instance, token: token, outcome: outcome}}) do
    conn
    |> put_status(if(outcome == :replayed, do: :ok, else: :created))
    |> json(%{
      "schema_version" => "symmetry.v2.enroll_response",
      "instance_id" => instance.id,
      "instance_token" => token,
      "token_expires_at" => DateTime.to_iso8601(instance.token_expires_at)
    })
  end

  defp respond(conn, {:error, {:entra, reason}}) when reason in [:group_claim_unresolved, :group_required] do
    conn |> put_status(:forbidden) |> json(%{"error" => Atom.to_string(reason)})
  end

  defp respond(conn, {:error, {:entra, reason}}) do
    conn
    |> put_status(:unauthorized)
    |> json(%{"error" => "invalid_enrollment_token_class", "code" => Atom.to_string(reason)})
  end

  defp respond(conn, {:error, reason}) do
    error(conn, reason)
  end

  defp error(conn, :enrollment_rate_limited) do
    conn |> put_status(:too_many_requests) |> json(%{"error" => "enrollment_rate_limited"})
  end

  defp error(conn, :instance_not_found) do
    conn |> put_status(:not_found) |> json(%{"error" => "instance_not_found"})
  end

  defp error(conn, reason)
       when reason in [
              :instance_revoked,
              :instance_kind_conflict,
              :instance_not_revoked,
              :instance_identity_mismatch,
              :enrollment_proof_reused,
              :enrollment_proof_superseded
            ] do
    conn |> put_status(:conflict) |> json(%{"error" => Atom.to_string(reason)})
  end

  defp error(conn, _reason) do
    conn |> put_status(:unauthorized) |> json(%{"error" => "invalid_enrollment_token_class"})
  end
end
