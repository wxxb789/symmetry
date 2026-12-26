defmodule SymmetryControl.Accounts do
  @moduledoc """
  Team identity, browser sessions, and the four v2 credential classes.

  Every resolver joins the credential to its owning user and (where derived) its
  parent credential at use time. Revocation therefore takes effect on the next
  HTTP, WebSocket, MCP, or run request instead of waiting for expiry.
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.AutomationGrants
  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Accounts.EnrollmentReceipt
  alias SymmetryControl.Accounts.EntraVerifier
  alias SymmetryControl.Accounts.Instance
  alias SymmetryControl.Accounts.LoginTransaction
  alias SymmetryControl.Accounts.RecallToken
  alias SymmetryControl.Accounts.Team
  alias SymmetryControl.Accounts.Token
  alias SymmetryControl.Accounts.User
  alias SymmetryControl.Accounts.UserSession
  alias SymmetryControl.Clock
  alias SymmetryControl.Cutover
  alias SymmetryControl.Execution.Fence
  alias SymmetryControl.Execution.Forfeit
  alias SymmetryControl.Repo
  alias SymmetryControl.Settings
  alias SymmetryControl.Workrooms.Notify
  alias SymmetryControl.Workrooms.Query

  @instance_token_days 90
  @recall_token_max_seconds 43_200
  @ws_grant_prefix "sym_ws_"
  @login_transaction_grace_seconds 3_600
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
      purge_login_transactions!()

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

    # Entra verification is provider HTTP whenever the JWKS cache is cold or stale.
    # It must stay outside the transaction: inside, a slow or failing provider holds the
    # pool connection and the login row lock past the refresh timeout.
    case EntraVerifier.verify_id_token(id_token) do
      {:ok, claims} ->
        Repo.transaction(fn ->
          transaction =
            Repo.one(
              from t in LoginTransaction,
                where: t.state_hash == ^state_hash,
                lock: "FOR UPDATE"
            )

          validate_login_transaction!(transaction, binding_hash)
          verify_nonce!(claims, transaction)

          transaction
          |> Ecto.Changeset.change(consumed_at: now())
          |> Repo.update!()

          user = upsert_user!(claims)
          {session, raw_token} = insert_session!(user)

          %{user: user, session: session, token: raw_token}
        end)

      {:error, reason} ->
        {:error, {:entra, reason}}
    end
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

  defp purge_login_transactions! do
    cutoff = DateTime.shift(now(), second: -@login_transaction_grace_seconds)

    Repo.delete_all(
      from t in LoginTransaction,
        where: t.expires_at < ^cutoff or (not is_nil(t.consumed_at) and t.consumed_at < ^cutoff)
    )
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
    {tid, oid} = {claims["tid"], claims["oid"]}
    email = claims["email"] || claims["preferred_username"] || claims["upn"]
    display_name = claims["name"] || email

    User
    |> Repo.get_by(entra_tid: tid, entra_oid: oid)
    |> save_user!(team.id, tid, oid, email, display_name)
  end

  defp save_user!(nil, team_id, tid, oid, email, display_name) do
    %User{group_verified_at: now()}
    |> User.changeset(%{
      team_id: team_id,
      entra_tid: tid,
      entra_oid: oid,
      email: email,
      display_name: display_name
    })
    |> Repo.insert!()
  end

  defp save_user!(%User{disabled_at: disabled}, _team_id, _tid, _oid, _email, _display_name) when not is_nil(disabled),
    do: Repo.rollback(:user_disabled)

  defp save_user!(%User{} = user, _team_id, _tid, _oid, email, display_name) do
    user
    |> Ecto.Changeset.change(%{
      email: email || user.email,
      display_name: display_name || user.display_name,
      group_verified_at: now()
    })
    |> Repo.update!()
  end

  @doc """
  Redeems one delegated enrollment proof exactly once.

  The proof digest, instance row, and issued credential are consumed in one transaction.
  Repeating the same proof returns the original instance credential, a different proof
  rotates the credential of the same `(owner, fingerprint)` instance, and a revoked
  instance can only be recovered through `re_enroll_instance/3`.
  """
  @spec enroll_instance(String.t(), map()) ::
          {:ok, %{user: User.t(), instance: Instance.t(), token: String.t(), outcome: :issued | :replayed}}
          | {:error, term()}
  def enroll_instance(access_token, attrs) do
    access_token
    |> consume_enrollment(attrs, nil)
    |> notify_enrollment_previews()
  end

  @spec re_enroll_instance(String.t(), String.t(), map()) ::
          {:ok, %{user: User.t(), instance: Instance.t(), token: String.t(), outcome: :issued}}
          | {:error, term()}
  def re_enroll_instance(instance_id, access_token, attrs) do
    with :ok <- settle_pending_forfeit(instance_id) do
      access_token
      |> consume_enrollment(attrs, instance_id)
      |> notify_enrollment_previews()
    end
  end

  # A crash after the revocation transaction commits leaves a pending ledger intent; complete
  # it before rotating the token and clearing `revoked_at`, so re-enrollment cannot bypass it.
  defp settle_pending_forfeit(instance_id) do
    with {:ok, uuid} <- Ecto.UUID.cast(instance_id),
         %{} = pending <-
           Repo.one(
             from(f in "instance_forfeits",
               where: f.instance_id == type(^uuid, :binary_id) and is_nil(f.settled_at),
               order_by: [asc: f.revoke_epoch],
               limit: 1,
               select: %{
                 revoke_epoch: f.revoke_epoch,
                 authority_user_id: f.authority_user_id,
                 declared_lost: f.declared_lost
               }
             )
           ) do
      case Forfeit.settle_instance(
             instance_id,
             pending.revoke_epoch,
             uuid_string(pending.authority_user_id),
             pending.declared_lost
           ) do
        {:ok, _receipt} -> :ok
        {:error, _reason} -> {:error, :instance_revoked}
      end
    else
      _ -> :ok
    end
  end

  defp notify_enrollment_previews({:ok, %{instance: %{id: instance_id}, outcome: :issued}} = result) do
    from(r in "runs",
      where: r.instance_id == type(^instance_id, :binary_id) and r.state in ["claimed", "running", "stopping"]
    )
    |> Query.room_ids_for_runs()
    |> Enum.each(&Notify.invalidate_previews(&1, %{}))

    result
  end

  defp notify_enrollment_previews(other), do: other

  @doc """
  Explicit operator-granted authorization for a dedicated Mode 3 PR review poster
  instance bound to one provider and provider actor identity. Ordinary automation
  enrollment never self-grants this capability.
  """
  defdelegate authorize_dedicated_poster(instance_id, operator_user_id, attrs),
    to: AutomationGrants

  @doc """
  Explicit operator-granted attestation that an active automation instance holds
  independently isolated VCS publication credentials bound to `(provider, principal)`
  and optional `credential_fingerprint` (P1-04). Never self-declared at enrollment and
  automatically cleared on revoke or re-enrollment.
  """
  defdelegate attest_isolated_vcs_custody(instance_id, operator_user_id, attrs_or_verified),
    to: AutomationGrants

  defp consume_enrollment(access_token, attrs, re_enroll_instance_id) do
    case EntraVerifier.verify_enrollment_token(access_token) do
      {:ok, claims} ->
        Repo.transaction(fn -> redeem_enrollment!(access_token, claims, attrs, re_enroll_instance_id) end)

      {:error, reason} ->
        {:error, {:entra, reason}}
    end
  end

  defp redeem_enrollment!(access_token, claims, attrs, re_enroll_instance_id) do
    Cutover.verify_not_draining!()
    proof_sha256 = Token.hash(access_token)
    user = upsert_user!(claims)

    case Repo.one(from r in EnrollmentReceipt, where: r.proof_sha256 == ^proof_sha256, lock: "FOR UPDATE") do
      %EnrollmentReceipt{} = receipt ->
        replay_enrollment!(receipt, user, attrs, re_enroll_instance_id)

      nil ->
        enforce_proof_deadline!(claims)
        Repo.delete_all(from r in EnrollmentReceipt, where: r.proof_expires_at < ^now())
        enforce_enrollment_rate_limit!(user)
        {instance, raw_token} = upsert_instance!(user, attrs, re_enroll_instance_id, claims)
        record_enrollment_receipt!(user, instance, proof_sha256, raw_token, claims)
        %{user: user, instance: instance, token: raw_token, outcome: :issued}
    end
  end

  defp enforce_proof_deadline!(claims) do
    if System.system_time(:second) >= claims["exp"] + Settings.clock_skew_seconds() do
      Repo.rollback({:entra, :token_expired})
    end
  end

  defp replay_enrollment!(receipt, user, attrs, re_enroll_instance_id) do
    cond do
      receipt.enrolling_user_id != user.id ->
        Repo.rollback(:enrollment_proof_reused)

      re_enroll_instance_id != nil and receipt.instance_id != re_enroll_instance_id ->
        Repo.rollback(:instance_identity_mismatch)

      true ->
        instance =
          Repo.one!(
            from i in Instance,
              where: i.id == ^receipt.instance_id,
              lock: "FOR UPDATE"
          )

        issued_token = receipt.issued_token_ciphertext

        cond do
          not is_nil(instance.revoked_at) ->
            Repo.rollback(:instance_revoked)

          instance.machine_fingerprint != attrs.machine_fingerprint or
              instance.instance_kind != attrs.instance_kind ->
            Repo.rollback(:enrollment_proof_reused)

          not Token.secure_compare(instance.token_sha256, Token.hash(issued_token)) ->
            Repo.rollback(:enrollment_proof_superseded)

          true ->
            %{user: user, instance: instance, token: issued_token, outcome: :replayed}
        end
    end
  end

  defp enforce_enrollment_rate_limit!(user) do
    window_start = DateTime.shift(now(), hour: -1)

    attempts =
      Repo.aggregate(
        from(r in EnrollmentReceipt,
          where: r.enrolling_user_id == ^user.id and r.inserted_at > ^window_start
        ),
        :count
      )

    if attempts >= Settings.enrollment_rate_limit_per_hour(), do: Repo.rollback(:enrollment_rate_limited)
  end

  defp record_enrollment_receipt!(user, instance, proof_sha256, raw_token, claims) do
    # Retain the consumed proof digest through the verifier's full acceptance window (exp + clock skew)
    # so another enrollment can never purge an admissible proof while EntraVerifier still accepts it.
    expires_at = DateTime.from_unix!(claims["exp"] + Settings.clock_skew_seconds())

    %EnrollmentReceipt{}
    |> EnrollmentReceipt.changeset(%{
      proof_sha256: proof_sha256,
      enrolling_user_id: user.id,
      instance_id: instance.id,
      issued_token_ciphertext: raw_token,
      proof_expires_at: expires_at
    })
    |> Repo.insert!()
  end

  defp upsert_instance!(user, attrs, re_enroll_instance_id, claims) do
    fingerprint = attrs.machine_fingerprint
    raw_token = Token.random("sym_inst_", 32)

    credential = %{
      token_sha256: Token.hash(raw_token),
      token_expires_at: in_seconds(@instance_token_days * 86_400),
      group_verified_at: now()
    }

    case Repo.one(
           from i in Instance,
             where: i.owner_user_id == ^user.id and i.machine_fingerprint == ^fingerprint,
             lock: "FOR UPDATE"
         ) do
      nil ->
        if re_enroll_instance_id != nil, do: Repo.rollback(:instance_not_found)
        enforce_proof_deadline!(claims)

        instance =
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
            # P1-07: Dedicated poster capability is NEVER self-declared during enrollment!
            dedicated_poster: false,
            poster_provider: nil,
            poster_actor: nil,
            # P1-04: Isolated VCS custody is NEVER self-declared during enrollment!
            isolated_vcs_custody_verified: false,
            isolated_vcs_provider: nil,
            isolated_vcs_principal: nil,
            isolated_vcs_credential_fingerprint: nil,
            status: "active"
          })
          |> Repo.insert!()

        {instance, raw_token}

      %Instance{} = instance ->
        existing = authorize_instance_transition!(instance, attrs, re_enroll_instance_id)

        if re_enroll_instance_id != nil do
          invalidate_instance_children!(existing.id)
        end

        # Recheck proof expiry AFTER acquiring blocking instance/child locks so waiting on
        # contention can never mint a new credential or save a receipt past `exp + skew`.
        enforce_proof_deadline!(claims)

        updated =
          existing
          |> Ecto.Changeset.change(
            Map.merge(
              %{
                hostname: attrs.hostname,
                os: attrs.os,
                arch: attrs.arch,
                revoked_at: nil,
                # P1-04: Clear isolated VCS custody attestation on re-enrollment so a new
                # incarnation can never inherit an old custody grant without fresh operator review!
                isolated_vcs_custody_verified: false,
                isolated_vcs_provider: nil,
                isolated_vcs_principal: nil,
                isolated_vcs_credential_fingerprint: nil,
                status: "active"
              },
              credential
            )
          )
          |> Repo.update!()

        {updated, raw_token}
    end
  end

  # Durably revoke all derived recall tokens and expire/rotate active run leases belonging to
  # a revoked instance before clearing `revoked_at` during explicit re-enrollment.
  defp invalidate_instance_children!(instance_id) do
    timestamp = now()
    {:ok, instance_uuid} = Ecto.UUID.dump(instance_id)

    Repo.update_all(
      from(r in RecallToken, where: r.parent_instance_id == ^instance_id and is_nil(r.revoked_at)),
      set: [revoked_at: timestamp]
    )

    run_ids =
      Repo.all(
        from(r in "runs",
          where: r.instance_id == ^instance_uuid,
          select: r.id
        )
      )

    if run_ids != [] do
      Repo.update_all(
        from(l in "leases",
          where: l.run_id in ^run_ids,
          update: [
            set: [
              lease_token_sha256: ^Token.hash(Token.random("sym_revoked_", 32)),
              expires_at: fragment("LEAST(?, ?)", l.expires_at, ^timestamp)
            ]
          ]
        ),
        []
      )
    end
  end

  defp authorize_instance_transition!(instance, attrs, re_enroll_instance_id) do
    cond do
      re_enroll_instance_id != nil and instance.id != re_enroll_instance_id ->
        Repo.rollback(:instance_identity_mismatch)

      re_enroll_instance_id != nil and is_nil(instance.revoked_at) ->
        Repo.rollback(:instance_not_revoked)

      instance.instance_kind != attrs.instance_kind ->
        Repo.rollback(:instance_kind_conflict)

      re_enroll_instance_id == nil and not is_nil(instance.revoked_at) ->
        Repo.rollback(:instance_revoked)

      true ->
        instance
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
    check_active(session.revoked_at, session.expires_at)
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
    check_active(instance.revoked_at, instance.token_expires_at)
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
    check_active(token.revoked_at, token.expires_at)
  end

  defp check_active(revoked_at, expires_at) do
    cond do
      not is_nil(revoked_at) -> {:error, :credential_revoked}
      expired?(expires_at) -> {:error, :credential_expired}
      true -> :ok
    end
  end

  defp check_recall_parent(%RecallToken{parent_instance_id: nil, parent_session_id: nil}),
    do: {:error, :credential_invalid}

  defp check_recall_parent(%RecallToken{parent_instance_id: instance_id}) when not is_nil(instance_id) do
    case Repo.get(Instance, instance_id) do
      nil -> {:error, :parent_revoked}
      %Instance{instance_kind: "member"} = instance -> check_instance(instance)
      %Instance{} -> {:error, :credential_invalid}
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
         :ok <- check_live_fence(run, lease),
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
        record: %{run: run, lease: lease, instance: instance}
      }

      {:ok, credential}
    else
      nil -> {:error, :credential_not_found}
      {:error, reason} -> {:error, reason}
    end
  end

  @doc "Reports whether a credential is allowed to access team Recall/MCP."
  # Base the negative isolation gate strictly on the authenticated instance's
  # trust class (`automation` is isolated; trusted member runs including
  # `readonly_review` are allowed to access team Recall).
  def recall_allowed?(%Credential{kind: :run_token, record: %{instance: %Instance{instance_kind: "automation"}}}) do
    false
  end

  def recall_allowed?(%Credential{}), do: true
  def recall_allowed?(_), do: false

  defp check_live_fence(run, lease) do
    if lease.claim_id == run.claim_id, do: :ok, else: {:error, :ownership_lost}
  end

  @doc "Reports whether a run-token credential still carries an unexpired lease."
  def live_run_credential?(%Credential{
        kind: :run_token,
        record: %{run: run, lease: %{expires_at: expires_at, claim_id: claim_id}}
      }) do
    run.current_generation == run.generation and claim_id == run.claim_id and Fence.lease_live?(expires_at, Clock.now())
  end

  def live_run_credential?(_credential), do: true

  defp compare_lease_token(stored, raw_token) do
    if Token.secure_compare(stored, Token.hash(raw_token)), do: :ok, else: {:error, :credential_invalid}
  end

  @spec run_row(String.t()) :: map() | nil
  def run_row(run_id) do
    case Ecto.UUID.cast(run_id) do
      {:ok, uuid} ->
        from(r in "runs",
          join: e in "execution_requests",
          on: e.id == r.execution_request_id,
          where: r.id == type(^uuid, :binary_id),
          select: map(r, ^@run_columns),
          select_merge: %{current_generation: e.current_generation, execution_request_kind: e.kind}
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
            runtime_epoch: l.runtime_epoch,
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
  def create_recall_token(
        %Credential{
          kind: :instance_token,
          record: %Instance{instance_kind: "member"},
          instance_id: instance_id,
          user_id: user_id
        },
        ttl_seconds
      )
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

  @doc """
  Mints the short-lived WebSocket grant the browser presents after its `HttpOnly` session.

  The grant is an HMAC over `(session_id, expiry)` with the endpoint secret; it carries no
  separate authority and dies with the session.
  """
  @spec create_ws_grant(Credential.t()) ::
          {:ok, %{token: String.t(), expires_at: DateTime.t()}} | {:error, :unauthorized}
  def create_ws_grant(%Credential{kind: :user_session, id: session_id}) do
    expires_at = DateTime.shift(now(), second: Settings.ws_grant_seconds())
    payload = Base.url_encode64("#{session_id}.#{DateTime.to_unix(expires_at)}", padding: false)
    {:ok, %{token: @ws_grant_prefix <> payload <> "." <> ws_grant_signature(payload), expires_at: expires_at}}
  end

  def create_ws_grant(_credential), do: {:error, :unauthorized}

  @spec authenticate_ws_grant(String.t() | nil) :: {:ok, Credential.t()} | {:error, atom()}
  def authenticate_ws_grant(nil), do: {:error, :missing_credential}

  def authenticate_ws_grant(@ws_grant_prefix <> rest = _token) do
    with [payload, signature] <- String.split(rest, ".", parts: 2),
         true <- Token.secure_compare(signature, ws_grant_signature(payload)),
         {:ok, decoded} <- Base.url_decode64(payload, padding: false),
         [session_id, expires_at] <- String.split(decoded, ".", parts: 2),
         {expires_at, ""} <- Integer.parse(expires_at),
         true <- System.system_time(:second) < expires_at,
         %UserSession{} = session <- Repo.get(UserSession, session_id),
         :ok <- check_session(session),
         %User{} = user <- Repo.get(User, session.user_id),
         :ok <- check_user(user) do
      {:ok, Credential.session(session, user, nil)}
    else
      {:error, reason} -> {:error, reason}
      _other -> {:error, :credential_invalid}
    end
  end

  def authenticate_ws_grant(_token), do: {:error, :credential_invalid}

  defp ws_grant_signature(payload) do
    :hmac
    |> :crypto.mac(:sha256, Settings.secret_key_base(), "ws-grant:" <> payload)
    |> Base.url_encode64(padding: false)
  end

  @spec revoke_instance(String.t(), String.t()) :: :ok | {:error, atom()}
  def revoke_instance(instance_id, user_id) do
    Forfeit.revoke_instance(instance_id, user_id)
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

        if count == 1 do
          disconnect_session_and_children(session_id)
          :ok
        else
          {:error, :not_found}
        end

      :error ->
        {:error, :not_found}
    end
  end

  @spec disable_user(String.t()) :: :ok | {:error, :not_found}
  def disable_user(user_id) do
    case Ecto.UUID.cast(user_id) do
      {:ok, uuid} ->
        {count, _rows} =
          Repo.update_all(
            from(u in User, where: u.id == type(^uuid, :binary_id) and is_nil(u.disabled_at)),
            set: [disabled_at: now(), updated_at: now()]
          )

        if count == 1 do
          disconnect_user_sockets(user_id)
          :ok
        else
          {:error, :not_found}
        end

      :error ->
        {:error, :not_found}
    end
  end

  @doc false
  def disconnect_instance_and_children(instance_id) do
    disconnect_socket(:instance_token, instance_id)

    recall_ids =
      Repo.all(from(r in RecallToken, where: r.parent_instance_id == ^instance_id, select: r.id))

    Enum.each(recall_ids, &disconnect_socket(:recall_mcp_token, &1))

    {:ok, instance_uuid} = Ecto.UUID.dump(instance_id)

    run_ids =
      Repo.all(from(r in "runs", where: r.instance_id == ^instance_uuid, select: r.id))

    Enum.each(run_ids, fn run_id -> disconnect_socket(:run_token, uuid_string(run_id)) end)
  end

  defp disconnect_session_and_children(session_id) do
    disconnect_socket(:user_session, session_id)

    recall_ids =
      Repo.all(from(r in RecallToken, where: r.parent_session_id == ^session_id, select: r.id))

    Enum.each(recall_ids, &disconnect_socket(:recall_mcp_token, &1))
  end

  defp disconnect_user_sockets(user_id) do
    session_ids = Repo.all(from(s in UserSession, where: s.user_id == ^user_id, select: s.id))
    Enum.each(session_ids, &disconnect_session_and_children/1)

    instance_ids = Repo.all(from(i in Instance, where: i.owner_user_id == ^user_id, select: i.id))
    Enum.each(instance_ids, &disconnect_instance_and_children/1)

    recall_ids = Repo.all(from(r in RecallToken, where: r.user_id == ^user_id, select: r.id))
    Enum.each(recall_ids, &disconnect_socket(:recall_mcp_token, &1))
  end

  @doc "The Phoenix socket topic for one credential, shared by sockets and revocation."
  def socket_topic(kind, id), do: "user_socket:#{kind}:#{id}"

  defp disconnect_socket(kind, id), do: SymmetryControlWeb.Endpoint.broadcast(socket_topic(kind, id), "disconnect", %{})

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
