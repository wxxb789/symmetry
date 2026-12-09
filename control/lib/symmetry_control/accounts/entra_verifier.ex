defmodule SymmetryControl.Accounts.EntraVerifier do
  @moduledoc """
  Strict Microsoft Entra v2 token classes.

  Browser login accepts identity tokens only; daemon enrollment accepts delegated
  v2 API access tokens only. The two classes differ by `scp`, `idtyp`, and `azp`,
  and each is verified against the same pinned issuer, tenant allowlist,
  audience, lifetime, and optional group policy.
  """

  alias SymmetryControl.Accounts.EntraJwks
  alias SymmetryControl.Settings

  require Logger

  @type class :: :id_token | :enrollment

  @type error ::
          :entra_not_configured
          | :token_invalid
          | :token_expired
          | :token_not_yet_valid
          | :unsupported_token_version
          | :tenant_not_allowed
          | :issuer_mismatch
          | :audience_mismatch
          | :authorized_party_mismatch
          | :missing_subject
          | :access_token_rejected_on_browser_login
          | :invalid_enrollment_token_class
          | :group_claim_unresolved
          | :group_required

  @spec verify_id_token(String.t()) :: {:ok, map()} | {:error, error()}
  def verify_id_token(token) when is_binary(token), do: verify(token, :id_token)

  @spec verify_enrollment_token(String.t()) :: {:ok, map()} | {:error, error()}
  def verify_enrollment_token(token) when is_binary(token), do: verify(token, :enrollment)

  defp verify(token, class) do
    with :ok <- ensure_configured(),
         {:ok, claims} <- signature(token),
         :ok <- common_claims(claims),
         :ok <- class_claims(claims, class),
         :ok <- group_policy(claims) do
      {:ok, claims}
    end
  end

  defp ensure_configured do
    if Settings.client_id() in [nil, ""] or Settings.tenant_ids() == [] do
      {:error, :entra_not_configured}
    else
      :ok
    end
  end

  defp signature(token) do
    case Joken.verify(token, nil, [{JokenJwks, strategy: EntraJwks}]) do
      {:ok, claims} when is_map(claims) ->
        {:ok, claims}

      {:error, reason} ->
        Logger.debug("entra signature rejection: #{inspect(reason)}")
        {:error, :token_invalid}
    end
  end

  defp common_claims(claims) do
    with :ok <- version(claims),
         :ok <- tenant(claims),
         :ok <- issuer(claims),
         :ok <- audience(claims),
         :ok <- lifetime(claims) do
      subject(claims)
    end
  end

  defp version(%{"ver" => "2.0"}), do: :ok
  defp version(_claims), do: {:error, :unsupported_token_version}

  defp tenant(claims) do
    tid = claims["tid"]

    cond do
      tid in [nil, ""] -> {:error, :tenant_not_allowed}
      tid not in Settings.tenant_ids() -> {:error, :tenant_not_allowed}
      true -> :ok
    end
  end

  defp issuer(%{"iss" => issuer, "tid" => tid}) when is_binary(issuer) and is_binary(tid) do
    if issuer == expected_issuer(tid), do: :ok, else: {:error, :issuer_mismatch}
  end

  defp issuer(_claims), do: {:error, :issuer_mismatch}

  defp expected_issuer(tid) do
    case Settings.entra(:issuer) do
      nil -> Settings.issuer_for_tid(tid)
      issuer -> if issuer_mentions_tid?(issuer, tid), do: issuer, else: Settings.issuer_for_tid(tid)
    end
  end

  defp issuer_mentions_tid?(issuer, tid) do
    issuer == "https://login.microsoftonline.com/#{tid}/v2.0" or
      issuer == "https://sts.windows.net/#{tid}/"
  end

  defp audience(%{"aud" => aud}) when is_binary(aud) do
    if aud == Settings.client_id(), do: :ok, else: {:error, :audience_mismatch}
  end

  defp audience(_claims), do: {:error, :audience_mismatch}

  defp lifetime(claims) do
    now = System.system_time(:second)
    skew = Settings.clock_skew_seconds()

    with :ok <- expire(claims["exp"], now, skew),
         :ok <- not_before(claims["nbf"], now, skew) do
      issued_at(claims["iat"], now, skew)
    end
  end

  defp expire(exp, _now, _skew) when not is_integer(exp), do: {:error, :token_invalid}

  defp expire(exp, now, skew) do
    if exp <= now - skew, do: {:error, :token_expired}, else: :ok
  end

  defp not_before(nil, _now, _skew), do: :ok
  defp not_before(nbf, _now, _skew) when not is_integer(nbf), do: {:error, :token_invalid}

  defp not_before(nbf, now, skew) do
    if nbf > now + skew, do: {:error, :token_not_yet_valid}, else: :ok
  end

  defp issued_at(nil, _now, _skew), do: :ok
  defp issued_at(iat, _now, _skew) when not is_integer(iat), do: {:error, :token_invalid}

  defp issued_at(iat, now, skew) do
    if iat > now + skew, do: {:error, :token_not_yet_valid}, else: :ok
  end

  defp subject(claims) do
    if present?(claims["oid"]), do: :ok, else: {:error, :missing_subject}
  end

  defp class_claims(claims, :id_token) do
    if present?(claims["scp"]) or claims["idtyp"] == "app" do
      {:error, :access_token_rejected_on_browser_login}
    else
      :ok
    end
  end

  defp class_claims(claims, :enrollment) do
    scopes = claims |> Map.get("scp", "") |> List.wrap() |> Enum.flat_map(&String.split(&1, " ", trim: true))

    cond do
      claims["idtyp"] == "app" -> {:error, :invalid_enrollment_token_class}
      not present?(claims["oid"]) -> {:error, :invalid_enrollment_token_class}
      claims["aud"] != Settings.client_id() -> {:error, :invalid_enrollment_token_class}
      claims["azp"] != Settings.client_id() -> {:error, :authorized_party_mismatch}
      "Instance.Enroll" not in scopes -> {:error, :invalid_enrollment_token_class}
      true -> :ok
    end
  end

  defp group_policy(claims) do
    case Settings.required_group_id() do
      nil ->
        :ok

      required ->
        cond do
          overage?(claims) -> {:error, :group_claim_unresolved}
          required in group_ids(claims) -> :ok
          true -> {:error, :group_required}
        end
    end
  end

  defp overage?(claims) do
    case claims["_claim_names"] do
      %{"groups" => _pointer} -> true
      _other -> claims["hasgroups"] in [true, "true"]
    end
  end

  defp group_ids(claims) do
    claims
    |> Map.get("groups", [])
    |> List.wrap()
    |> Enum.filter(&is_binary/1)
  end

  defp present?(value), do: is_binary(value) and value != ""
end
