defmodule SymmetryControlWeb.InstanceController do
  use SymmetryControlWeb, :controller

  alias SymmetryControl.Accounts
  alias SymmetryControlWeb.Protocol
  alias SymmetryControlWeb.WireErrors

  def enroll(conn, _params) do
    case Protocol.decode(conn) do
      {:ok, attrs} -> respond(conn, Accounts.enroll_instance(attrs["access_token"], instance_attrs(attrs)))
      {:error, code, message} -> malformed(conn, code, message)
    end
  end

  def re_enroll(conn, %{"instance_id" => instance_id}) do
    case Protocol.decode(conn) do
      {:ok, attrs} ->
        respond(conn, Accounts.re_enroll_instance(instance_id, attrs["access_token"], instance_attrs(attrs)))

      {:error, code, message} ->
        malformed(conn, code, message)
    end
  end

  def revoke(conn, %{"instance_id" => instance_id}) do
    case Accounts.revoke_instance(instance_id, conn.assigns.credential.user_id) do
      :ok -> send_resp(conn, :no_content, "")
      {:error, :not_found} -> WireErrors.error(conn, :instance_not_found)
    end
  end

  def authorize_poster(conn, %{"instance_id" => instance_id}) do
    with {:ok, body} <- Protocol.decode(conn),
         {:ok, instance} <-
           Accounts.authorize_dedicated_poster(instance_id, conn.assigns.credential.user_id, %{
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
      {:error, code, message} -> malformed(conn, code, message)
      {:error, :not_found} -> WireErrors.error(conn, :instance_not_found)
      {:error, reason} -> WireErrors.error(conn, reason)
    end
  end

  def attest_vcs_custody(conn, %{"instance_id" => instance_id}) do
    with {:ok, body} <- Protocol.decode(conn),
         verified when is_boolean(verified) <- Map.get(body, "isolated_vcs_custody_verified", true),
         {:ok, instance} <-
           Accounts.attest_isolated_vcs_custody(instance_id, conn.assigns.credential.user_id, %{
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
      {:error, code, message} -> malformed(conn, code, message)
      {:error, :not_found} -> WireErrors.error(conn, :instance_not_found)
      {:error, reason} -> WireErrors.error(conn, reason)
      _other -> WireErrors.invalid_fields(conn, %{"isolated_vcs_custody_verified" => "invalid_request"})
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

  defp respond(conn, {:error, {:entra, reason}})
       when reason in [
              :instance_revoked,
              :instance_not_revoked,
              :instance_kind_conflict,
              :instance_identity_mismatch,
              :enrollment_proof_reused,
              :enrollment_proof_superseded
            ] do
    WireErrors.error(conn, reason, status: 409)
  end

  defp respond(conn, {:error, {:entra, reason}}) when reason in [:group_claim_unresolved, :group_required] do
    WireErrors.error(conn, reason, status: 403)
  end

  defp respond(conn, {:error, {:entra, reason}}) do
    WireErrors.error(conn, :invalid_enrollment_token_class, status: 401, context: %{code: entra_code(reason)})
  end

  defp respond(conn, {:error, reason}) when is_atom(reason) do
    WireErrors.error(conn, reason)
  end

  defp entra_code(:token_expired), do: "token_expired"
  defp entra_code(:token_invalid), do: "token_invalid"
  defp entra_code(:authorized_party_mismatch), do: "authorized_party_mismatch"
  defp entra_code(:missing_subject), do: "missing_subject"
  defp entra_code(:jwks_stale), do: "jwks_stale"
  defp entra_code(:token_not_yet_valid), do: "token_not_yet_valid"
  defp entra_code(:tenant_not_allowed), do: "tenant_not_allowed"
  defp entra_code(:issuer_mismatch), do: "issuer_mismatch"
  defp entra_code(:audience_mismatch), do: "audience_mismatch"
  defp entra_code(:access_token_rejected_on_browser_login), do: "access_token_rejected_on_browser_login"
  defp entra_code(_reason), do: "token_rejected"

  defp malformed(conn, code, message) do
    WireErrors.error(conn, Protocol.malformed_code(code),
      status: 400,
      context: %{class: to_string(code)},
      detail: message
    )
  end
end
