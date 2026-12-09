defmodule SymmetryControl.Accounts do
  @moduledoc """
  Team identity, browser sessions, and the four v2 credential classes.

  Every resolver joins the credential to its owning user and (where derived) its
  parent credential at use time. Revocation therefore takes effect on the next
  HTTP, WebSocket, MCP, or run request instead of waiting for expiry.
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Accounts.EntraVerifier
  alias SymmetryControl.Accounts.Instance
  alias SymmetryControl.Accounts.LoginTransaction
  alias SymmetryControl.Accounts.RecallToken
  alias SymmetryControl.Accounts.Team
  alias SymmetryControl.Accounts.Token
  alias SymmetryControl.Accounts.User
  alias SymmetryControl.Accounts.UserSession
  alias SymmetryControl.Repo
  alias SymmetryControl.Settings

  @instance_token_days 90
  @recall_token_max_seconds 43_200
  @run_columns [
    :id,
    :instance_id,
    :generation,
    :claim_id,
    :state,
    :terminal_transition_id,
    :terminal_body_sha256,
    :terminal_body,
    :terminal_accepted_at
  ]

  def ensure_team! do
    case Repo.one(from t in Team, order_by: [asc: t.inserted_at], limit: 1) do
      %Team{} = team ->
        team

      nil ->
        attrs = %{
          slug: "default",
          name: "Symmetry",
          allowed_tenant_ids: Settings.tenant_ids(),
          required_group_id: Settings.required_group_id()
        }

        %Team{}
        |> Team.changeset(attrs)
        |> Repo.insert!()
    end
  rescue
    Ecto.ConstraintError ->
      Repo.one!(from t in Team, order_by: [asc: t.inserted_at], limit: 1)
  end

  @spec start_login(String.t(), String.t() | nil) ::
          {:ok, %{state: String.t(), binding: String.t(), authorize_url: String.t(), expires_at: DateTime.t()}}
          | {:error, :entra_not_configured}
  def start_login(code_challenge, return_to) do
    with {:ok, client_id} <- fetch_client_id(),
         {:ok, authority} <- fetch_authority() do
      state = Token.random("", 32)
      nonce = Token.random("", 32)
      binding = Token.random("", 32)
      expires_at = in_seconds(Settings.login_transaction_max_age_seconds())

      %LoginTransaction{}
      |> LoginTransaction.changeset(%{
        state_hash: Token.hash(state),
        nonce_hash: Token.hash(nonce),
        browser_binding_hash: Token.hash(binding),
        code_challenge: code_challenge,
        return_to: return_to,
        expires_at: expires_at
      })
      |> Repo.insert!()

      query =
        URI.encode_query(%{
          "client_id" => client_id,
          "response_type" => "code",
          "redirect_uri" => Settings.public_origin() <> "/portal/auth/callback",
          "response_mode" => "query",
          "scope" => "openid profile email",
          "state" => state,
          "nonce" => nonce,
          "code_challenge" => code_challenge,
          "code_challenge_method" => "S256"
        })

      {:ok,
       %{
         state: state,
         binding: binding,
         authorize_url: authority <> "/oauth2/v2.0/authorize?" <> query,
         expires_at: expires_at
       }}
    end
  end

  @spec complete_login(String.t(), String.t(), String.t() | nil) ::
          {:ok, %{user: User.t(), session: UserSession.t(), token: String.t()}} | {:error, term()}
  def complete_login(state, id_token, binding) do
    state_hash = Token.hash(state)
    binding_hash = Token.hash(binding || "")

    Repo.transaction(fn ->
      transaction =
        Repo.one(
          from t in LoginTransaction,
            where: t.state_hash == ^state_hash,
            lock: "FOR UPDATE"
        )

      validate_login_transaction!(transaction, binding_hash)
      claims = verify_id_token!(id_token)
      verify_nonce!(claims, transaction)

      transaction
      |> Ecto.Changeset.change(consumed_at: now())
      |> Repo.update!()

      user = upsert_user!(claims)
      {session, raw_token} = insert_session!(user)

      %{user: user, session: session, token: raw_token}
    end)
  end

  defp validate_login_transaction!(nil, _binding_hash), do: Repo.rollback(:login_transaction_invalid)

  defp validate_login_transaction!(%LoginTransaction{consumed_at: consumed}, _binding_hash) when not is_nil(consumed),
    do: Repo.rollback(:login_transaction_consumed)

  defp validate_login_transaction!(%LoginTransaction{} = transaction, binding_hash) do
    cond do
      expired?(transaction.expires_at) -> Repo.rollback(:login_transaction_expired)
      not Token.secure_compare(transaction.browser_binding_hash, binding_hash) -> Repo.rollback(:browser_binding_mismatch)
      true -> :ok
    end
  end

  defp verify_id_token!(id_token) do
    case EntraVerifier.verify_id_token(id_token) do
      {:ok, claims} -> claims
      {:error, reason} -> Repo.rollback({:entra, reason})
    end
  end

  defp verify_nonce!(claims, transaction) do
    nonce = claims["nonce"]

    if is_binary(nonce) and Token.secure_compare(Token.hash(nonce), transaction.nonce_hash) do
      :ok
    else
      Repo.rollback(:nonce_mismatch)
    end
  end

  def create_session(user) do
    {session, raw_token} = insert_session!(user)
    {:ok, session, raw_token}
  end

  defp insert_session!(user) do
    raw_token = Token.random("sym_sess_", 32)

    session =
      %UserSession{}
      |> UserSession.changeset(%{
        user_id: user.id,
        token_sha256: Token.hash(raw_token),
        expires_at: in_seconds(Settings.session_max_age_seconds()),
        created_at: now()
      })
      |> Repo.insert!()

    {session, raw_token}
  end

  @spec upsert_user!(map()) :: User.t()
  def upsert_user!(claims) do
    team = ensure_team!()
    tid = claims["tid"]
    oid = claims["oid"]
    email = claims["email"] || claims["preferred_username"] || claims["upn"]
    display_name = claims["name"] || email

    case Repo.one(from u in User, where: u.entra_tid == ^tid and u.entra_oid == ^oid) do
      nil ->
        %User{group_verified_at: now()}
        |> User.changeset(%{
          team_id: team.id,
          entra_tid: tid,
          entra_oid: oid,
          email: email,
          display_name: display_name
        })
        |> Repo.insert!()

      %User{disabled_at: disabled} when not is_nil(disabled) ->
        Repo.rollback(:user_disabled)

      %User{} = user ->
        user
        |> Ecto.Changeset.change(%{
          email: email || user.email,
          display_name: display_name || user.display_name,
          group_verified_at: now()
        })
        |> Repo.update!()
    end
  end

  @spec enroll_instance(String.t(), map()) ::
          {:ok, %{user: User.t(), instance: Instance.t(), token: String.t()}} | {:error, term()}
  def enroll_instance(access_token, attrs) do
    case EntraVerifier.verify_enrollment_token(access_token) do
      {:ok, claims} ->
        Repo.transaction(fn ->
          user = upsert_user!(claims)
          raw_token = Token.random("sym_inst_", 32)

          credential = %{
            token_sha256: Token.hash(raw_token),
            token_expires_at: in_seconds(@instance_token_days * 86_400),
            group_verified_at: now()
          }

          instance = upsert_instance!(user, attrs, credential)
          %{user: user, instance: instance, token: raw_token}
        end)

      {:error, reason} ->
        {:error, {:entra, reason}}
    end
  end

  defp upsert_instance!(user, attrs, credential) do
    fingerprint = attrs.machine_fingerprint

    case Repo.one(from i in Instance, where: i.owner_user_id == ^user.id and i.machine_fingerprint == ^fingerprint) do
      nil ->
        %Instance{}
        |> Instance.changeset(%{
          owner_user_id: user.id,
          instance_kind: attrs.instance_kind,
          hostname: attrs.hostname,
          os: attrs.os,
          arch: attrs.arch,
          machine_fingerprint: fingerprint,
          token_sha256: credential.token_sha256,
          token_expires_at: credential.token_expires_at,
          group_verified_at: credential.group_verified_at,
          status: "active"
        })
        |> Repo.insert!()

      %Instance{} = instance ->
        instance
        |> Ecto.Changeset.change(
          Map.merge(
            %{
              instance_kind: attrs.instance_kind,
              hostname: attrs.hostname,
              os: attrs.os,
              arch: attrs.arch,
              revoked_at: nil,
              status: "active"
            },
            credential
          )
        )
        |> Repo.update!()
    end
  end

  @spec authenticate_session(String.t() | nil) :: {:ok, Credential.t()} | {:error, atom()}
  def authenticate_session(nil), do: {:error, :missing_credential}

  def authenticate_session(raw_token) when is_binary(raw_token) do
    with %UserSession{} = session <- Repo.one(from s in UserSession, where: s.token_sha256 == ^Token.hash(raw_token)),
         :ok <- check_session(session),
         %User{} = user <- Repo.get(User, session.user_id),
         :ok <- check_user(user) do
      {:ok, Credential.session(session, user, raw_token)}
    else
      nil -> {:error, :credential_not_found}
      {:error, reason} -> {:error, reason}
    end
  end

  defp check_session(session) do
    cond do
      not is_nil(session.revoked_at) -> {:error, :credential_revoked}
      expired?(session.expires_at) -> {:error, :credential_expired}
      true -> :ok
    end
  end

  defp check_user(%User{disabled_at: disabled}) when not is_nil(disabled), do: {:error, :user_disabled}
  defp check_user(_user), do: :ok

  @spec authenticate_instance(String.t() | nil) :: {:ok, Credential.t()} | {:error, atom()}
  def authenticate_instance(nil), do: {:error, :missing_credential}

  def authenticate_instance(raw_token) when is_binary(raw_token) do
    with %Instance{} = instance <- Repo.one(from i in Instance, where: i.token_sha256 == ^Token.hash(raw_token)),
         :ok <- check_instance(instance),
         %User{} = user <- Repo.get(User, instance.owner_user_id),
         :ok <- check_user(user) do
      {:ok, Credential.instance(instance, user)}
    else
      nil -> {:error, :credential_not_found}
      {:error, reason} -> {:error, reason}
    end
  end

  defp check_instance(instance) do
    cond do
      not is_nil(instance.revoked_at) -> {:error, :credential_revoked}
      expired?(instance.token_expires_at) -> {:error, :credential_expired}
      true -> :ok
    end
  end

  @spec authenticate_recall(String.t() | nil) :: {:ok, Credential.t()} | {:error, atom()}
  def authenticate_recall(nil), do: {:error, :missing_credential}

  def authenticate_recall(raw_token) when is_binary(raw_token) do
    with %RecallToken{} = token <- Repo.one(from r in RecallToken, where: r.token_sha256 == ^Token.hash(raw_token)),
         :ok <- check_recall(token),
         %User{} = user <- Repo.get(User, token.user_id),
         :ok <- check_user(user),
         :ok <- check_recall_parent(token) do
      {:ok, Credential.recall(token, user)}
    else
      nil -> {:error, :credential_not_found}
      {:error, reason} -> {:error, reason}
    end
  end

  defp check_recall(token) do
    cond do
      not is_nil(token.revoked_at) -> {:error, :credential_revoked}
      expired?(token.expires_at) -> {:error, :credential_expired}
      true -> :ok
    end
  end

  defp check_recall_parent(%RecallToken{parent_instance_id: nil, parent_session_id: nil}),
    do: {:error, :credential_invalid}

  defp check_recall_parent(%RecallToken{parent_instance_id: instance_id}) when not is_nil(instance_id) do
    case Repo.get(Instance, instance_id) do
      nil -> {:error, :parent_revoked}
      instance -> check_instance(instance)
    end
  end

  defp check_recall_parent(%RecallToken{parent_session_id: session_id}) do
    case Repo.get(UserSession, session_id) do
      nil -> {:error, :parent_revoked}
      session -> check_session(session)
    end
  end

  @spec authenticate_run(String.t(), String.t() | nil) :: {:ok, Credential.t()} | {:error, atom()}
  def authenticate_run(_run_id, nil), do: {:error, :missing_credential}

  def authenticate_run(run_id, raw_token) when is_binary(raw_token) do
    with %{} = run <- run_row(run_id),
         %{} = lease <- lease_row(run_id),
         :ok <- compare_lease_token(lease.lease_token_sha256, raw_token),
         %Instance{} = instance <- Repo.get(Instance, run.instance_id),
         :ok <- check_instance(instance),
         %User{} = user <- Repo.get(User, instance.owner_user_id),
         :ok <- check_user(user) do
      credential = %Credential{
        kind: :run_token,
        id: run.id,
        user_id: user.id,
        instance_id: instance.id,
        raw_token: raw_token,
        expires_at: lease.expires_at,
        group_verified_at: instance.group_verified_at || user.group_verified_at,
        user: user,
        record: %{run: run, lease: lease}
      }

      {:ok, credential}
    else
      nil -> {:error, :credential_not_found}
      {:error, reason} -> {:error, reason}
    end
  end

  defp compare_lease_token(stored, raw_token) do
    if Token.secure_compare(stored, Token.hash(raw_token)), do: :ok, else: {:error, :credential_invalid}
  end

  @spec run_row(String.t()) :: map() | nil
  def run_row(run_id) do
    case Ecto.UUID.cast(run_id) do
      {:ok, uuid} ->
        from(r in "runs",
          where: r.id == type(^uuid, :binary_id),
          select: map(r, ^@run_columns)
        )
        |> Repo.one()
        |> normalize_run()

      :error ->
        nil
    end
  end

  defp lease_row(run_id) do
    case Ecto.UUID.cast(run_id) do
      {:ok, uuid} ->
        from(l in "leases",
          where: l.run_id == type(^uuid, :binary_id),
          select: %{
            run_id: l.run_id,
            claim_id: l.claim_id,
            lease_token_sha256: l.lease_token_sha256,
            expires_at: l.expires_at
          }
        )
        |> Repo.one()
        |> normalize_lease()

      :error ->
        nil
    end
  end

  defp normalize_run(nil), do: nil

  defp normalize_run(run) do
    run
    |> Map.update!(:id, &uuid_string/1)
    |> Map.update!(:instance_id, &uuid_string/1)
    |> Map.update!(:claim_id, &uuid_string/1)
  end

  defp normalize_lease(nil), do: nil
  defp normalize_lease(lease), do: Map.update!(lease, :claim_id, &uuid_string/1)

  defp uuid_string(<<_::128>> = value), do: Ecto.UUID.load!(value)
  defp uuid_string(value), do: value

  @spec create_recall_token(Credential.t(), pos_integer()) ::
          {:ok, %{token: RecallToken.t(), raw_token: String.t()}} | {:error, atom()}
  def create_recall_token(%Credential{kind: :instance_token, instance_id: instance_id, user_id: user_id}, ttl_seconds)
      when not is_nil(instance_id) do
    raw_token = Token.random("sym_recall_", 32)
    ttl = min(ttl_seconds, @recall_token_max_seconds)

    %RecallToken{}
    |> RecallToken.changeset(%{
      user_id: user_id,
      parent_instance_id: instance_id,
      token_sha256: Token.hash(raw_token),
      expires_at: in_seconds(ttl)
    })
    |> Repo.insert()
    |> case do
      {:ok, token} -> {:ok, %{token: token, raw_token: raw_token}}
      {:error, _changeset} -> {:error, :credential_invalid}
    end
  end

  def create_recall_token(_credential, _ttl_seconds), do: {:error, :unauthorized}

  @spec revoke_instance(String.t(), String.t()) :: :ok | {:error, :not_found}
  def revoke_instance(instance_id, user_id) do
    case Ecto.UUID.cast(instance_id) do
      {:ok, uuid} ->
        {count, _rows} =
          Repo.update_all(
            from(i in Instance,
              where: i.id == type(^uuid, :binary_id) and i.owner_user_id == ^user_id and is_nil(i.revoked_at)
            ),
            set: [revoked_at: now(), updated_at: now()]
          )

        if count == 1, do: :ok, else: {:error, :not_found}

      :error ->
        {:error, :not_found}
    end
  end

  @spec revoke_session(String.t(), String.t()) :: :ok | {:error, :not_found}
  def revoke_session(session_id, user_id) do
    case Ecto.UUID.cast(session_id) do
      {:ok, uuid} ->
        {count, _rows} =
          Repo.update_all(
            from(s in UserSession,
              where: s.id == type(^uuid, :binary_id) and s.user_id == ^user_id and is_nil(s.revoked_at)
            ),
            set: [revoked_at: now()]
          )

        if count == 1, do: :ok, else: {:error, :not_found}

      :error ->
        {:error, :not_found}
    end
  end

  @spec group_revalidation_required?(Credential.t()) :: boolean()
  def group_revalidation_required?(%Credential{group_verified_at: nil}) do
    not is_nil(Settings.required_group_id())
  end

  def group_revalidation_required?(%Credential{group_verified_at: verified_at}) do
    case Settings.required_group_id() do
      nil ->
        false

      _required ->
        DateTime.after?(now(), DateTime.shift(verified_at, second: Settings.group_revalidation_seconds()))
    end
  end

  defp fetch_client_id do
    case Settings.client_id() do
      nil -> {:error, :entra_not_configured}
      "" -> {:error, :entra_not_configured}
      client_id -> {:ok, client_id}
    end
  end

  defp fetch_authority do
    tenant_id = Settings.entra(:tenant_id)

    case {tenant_id, Settings.entra(:issuer)} do
      {nil, nil} -> {:error, :entra_not_configured}
      {tid, nil} when is_binary(tid) -> {:ok, endpoint_base(Settings.issuer_for_tid(tid))}
      {_tid, issuer} when is_binary(issuer) -> {:ok, endpoint_base(issuer)}
      _other -> {:error, :entra_not_configured}
    end
  end

  defp endpoint_base(authority), do: authority |> String.trim_trailing("/") |> String.replace_suffix("/v2.0", "")

  defp expired?(%DateTime{} = value), do: DateTime.compare(now(), value) != :lt
  defp expired?(_value), do: true

  defp in_seconds(seconds), do: DateTime.shift(now(), second: seconds)

  defp now, do: DateTime.truncate(DateTime.utc_now(), :microsecond)
end
