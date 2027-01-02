defmodule SymmetryControl.Accounts.EntraVerifier do
  @moduledoc """
  Strict Microsoft Entra v2 token classes.

  Browser login accepts identity tokens only; daemon enrollment accepts delegated
  v2 API access tokens only. The two classes differ by `scp`, `idtyp`, and `azp`,
  and each is verified against the same pinned issuer, tenant allowlist,
  audience, lifetime, and optional group policy.
  """

  alias SymmetryControl.Accounts.EntraJwks
  alias SymmetryControl.Clock
  alias SymmetryControl.Settings

  require Logger

  @type class :: :id_token | :enrollment

  @type error ::
          :entra_not_configured
          | :token_invalid
          | :token_expired
          | :token_not_yet_valid
          | :jwks_stale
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
    with :ok <- jwks_fresh() do
      case Joken.verify(token, nil, [{JokenJwks, strategy: EntraJwks}]) do
        {:ok, claims} when is_map(claims) ->
          {:ok, claims}

        {:error, reason} ->
          Logger.debug("entra signature rejection: #{inspect(reason)}")
          {:error, :token_invalid}
      end
    end
  end

  defp jwks_fresh do
    if EntraJwks.fresh?() do
      :ok
    else
      case EntraJwks.force_refresh(EntraJwks.force_refresh_timeout_ms()) do
        {:ok, _} ->
          if EntraJwks.fresh?() do
            :ok
          else
            Logger.error("entra JWKS cache remained stale after refresh")
            {:error, :jwks_stale}
          end

        _other ->
          Logger.error("entra JWKS cache is older than the configured maximum key age")
          {:error, :jwks_stale}
      end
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

  defp expected_issuer(tid), do: Settings.issuer_for_tid(tid)

  defp audience(%{"aud" => aud}) when is_binary(aud) do
    if aud == Settings.client_id(), do: :ok, else: {:error, :audience_mismatch}
  end

  defp audience(_claims), do: {:error, :audience_mismatch}

  defp lifetime(claims) do
    now = DateTime.to_unix(Clock.now())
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

  defp not_before(nbf, _now, _skew) when not is_integer(nbf), do: {:error, :token_invalid}
  defp not_before(nbf, now, skew), do: not_future(nbf, now, skew)

  defp issued_at(iat, _now, _skew) when not is_integer(iat), do: {:error, :token_invalid}
  defp issued_at(iat, now, skew), do: not_future(iat, now, skew)

  defp not_future(timestamp, now, skew), do: if(timestamp > now + skew, do: {:error, :token_not_yet_valid}, else: :ok)

  defp subject(claims) do
    if present?(claims["oid"]) and present?(claims["sub"]), do: :ok, else: {:error, :missing_subject}
  end

  defp class_claims(claims, :id_token) do
    if Map.has_key?(claims, "scp") or claims["idtyp"] == "app" do
      {:error, :access_token_rejected_on_browser_login}
    else
      :ok
    end
  end

  defp class_claims(claims, :enrollment) do
    cond do
      claims["idtyp"] == "app" ->
        {:error, :invalid_enrollment_token_class}

      not is_binary(claims["scp"]) ->
        {:error, :invalid_enrollment_token_class}

      claims["azp"] != Settings.client_id() ->
        {:error, :authorized_party_mismatch}

      "Instance.Enroll" not in String.split(claims["scp"], " ", trim: true) ->
        {:error, :invalid_enrollment_token_class}

      true ->
        :ok
    end
  end

  defp group_policy(claims) do
    case Settings.required_group_id() do
      nil ->
        :ok

      required ->
        if overage?(claims) do
          {:error, :group_claim_unresolved}
        else
          check_group_membership(claims["groups"], required)
        end
    end
  end

  defp overage?(claims) do
    has_claim_names_overage?(claims) or has_groups_marker?(claims)
  end

  defp has_claim_names_overage?(claims) do
    if Map.has_key?(claims, "_claim_names") do
      case claims["_claim_names"] do
        %{"groups" => _pointer} -> true
        claim_names when is_map(claim_names) -> false
        # Explicit null or non-map _claim_names fails closed as unresolved overage.
        _malformed -> true
      end
    else
      false
    end
  end

  defp has_groups_marker?(claims) do
    if Map.has_key?(claims, "hasgroups") do
      case claims["hasgroups"] do
        false -> false
        "false" -> false
        true -> true
        "true" -> true
        # Explicit null or any non-boolean/non-false hasgroups marker fails closed.
        _malformed -> true
      end
    else
      false
    end
  end

  defp check_group_membership(nil, _required), do: {:error, :group_required}

  defp check_group_membership(groups, required) when is_list(groups) do
    if Enum.all?(groups, &(is_binary(&1) and &1 != "")) do
      if required in groups, do: :ok, else: {:error, :group_required}
    else
      {:error, :group_claim_unresolved}
    end
  end

  # Scalar strings or non-list `groups` claims fail closed.
  defp check_group_membership(_malformed, _required), do: {:error, :group_claim_unresolved}

  defp present?(value), do: is_binary(value) and value != ""
end
