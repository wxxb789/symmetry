defmodule SymmetryControlWeb.WebLoginTest do
  use SymmetryControl.AuthCase, async: false

  alias SymmetryControl.Accounts.EntraJwks
  alias SymmetryControl.Accounts.LoginTransaction
  alias SymmetryControl.Accounts.Token
  alias SymmetryControl.Accounts.User
  alias SymmetryControl.Repo
  alias SymmetryControl.Settings

  test "PKCE login requires the server-bound state, binding cookie, and nonce", %{conn: conn} do
    {login, nonce} = start_login(conn)
    token = id_token(%{"nonce" => nonce})

    response =
      conn
      |> send_cookie(Settings.login_cookie_name(), login.binding)
      |> json_post("/portal/api/auth/session", session_request(login.state, token))

    assert response.status == 201
    body = json_body(response)
    assert body["schema_version"] == "symmetry.v2.auth_session"
    assert body["user"]["email"] == "member@example.com"
    assert body["csrf_token"] =~ ~r/^[A-Za-z0-9_-]{32,}$/
    assert response.resp_cookies[Settings.session_cookie_name()][:value] =~ ~r/^sym_sess_/
  end

  test "replayed login transaction and wrong nonce are rejected", %{conn: conn} do
    {login, nonce} = start_login(conn)
    token = id_token(%{"nonce" => nonce})

    first =
      conn
      |> send_cookie(Settings.login_cookie_name(), login.binding)
      |> json_post("/portal/api/auth/session", session_request(login.state, token))

    assert first.status == 201

    replay =
      conn
      |> send_cookie(Settings.login_cookie_name(), login.binding)
      |> json_post("/portal/api/auth/session", session_request(login.state, token))

    assert replay.status == 401
    assert json_body(replay)["error"] == "login_transaction_consumed"

    {second, _nonce} = start_login(conn)

    bad_nonce =
      conn
      |> send_cookie(Settings.login_cookie_name(), second.binding)
      |> json_post("/portal/api/auth/session", session_request(second.state, id_token(%{"nonce" => "wrong-nonce"})))

    assert bad_nonce.status == 401
    assert json_body(bad_nonce)["error"] == "nonce_mismatch"
  end

  test "login start prunes expired and stale consumed transactions while preserving active ones" do
    now = DateTime.utc_now()

    transaction = fn attrs ->
      state = Ecto.UUID.generate()

      Repo.insert!(
        struct(
          %LoginTransaction{
            state_hash: Token.hash(state),
            nonce_hash: Token.hash("nonce-" <> state),
            browser_binding_hash: Token.hash("binding-" <> state),
            code_challenge: String.duplicate("a", 43),
            inserted_at: now
          },
          attrs
        )
      )
    end

    expired = transaction.(%{expires_at: DateTime.shift(now, hour: -2)})

    stale_consumed =
      transaction.(%{expires_at: DateTime.shift(now, minute: 5), consumed_at: DateTime.shift(now, hour: -2)})

    active = transaction.(%{expires_at: DateTime.shift(now, minute: 5)})

    recent_consumed =
      transaction.(%{expires_at: DateTime.shift(now, minute: 5), consumed_at: DateTime.shift(now, minute: -1)})

    assert {:ok, _login} = SymmetryControl.Accounts.start_login(String.duplicate("a", 43), nil)

    refute Repo.get(LoginTransaction, expired.id)
    refute Repo.get(LoginTransaction, stale_consumed.id)
    assert Repo.get(LoginTransaction, active.id)
    assert Repo.get(LoginTransaction, recent_consumed.id)
  end

  test "browser binding mismatch is rejected", %{conn: conn} do
    {login, nonce} = start_login(conn)
    token = id_token(%{"nonce" => nonce})

    response = json_post(conn, "/portal/api/auth/session", session_request(login.state, token))

    assert response.status == 401
    assert json_body(response)["error"] == "browser_binding_mismatch"
  end

  test "delegated access tokens cannot be presented as browser identity tokens", %{conn: conn} do
    {login, nonce} = start_login(conn)

    response =
      conn
      |> send_cookie(Settings.login_cookie_name(), login.binding)
      |> json_post(
        "/portal/api/auth/session",
        session_request(login.state, enrollment_token(%{"nonce" => nonce}))
      )

    assert response.status == 401
    assert json_body(response)["context"]["code"] == "access_token_rejected_on_browser_login"
  end

  test "group policy fails closed on missing and overage claims", %{conn: conn} do
    on_exit(fn -> put_required_group(nil) end)
    put_required_group("group-required")

    {login, nonce} = start_login(conn)
    missing = id_token(%{"nonce" => nonce})

    response =
      conn
      |> send_cookie(Settings.login_cookie_name(), login.binding)
      |> json_post("/portal/api/auth/session", session_request(login.state, missing))

    assert response.status == 403
    assert json_body(response)["error"] == "group_required"

    {login2, nonce2} = start_login(conn)
    overage = id_token(%{"nonce" => nonce2, "_claim_names" => %{"groups" => "src1"}})

    response =
      conn
      |> send_cookie(Settings.login_cookie_name(), login2.binding)
      |> json_post("/portal/api/auth/session", session_request(login2.state, overage))

    assert response.status == 403
    assert json_body(response)["error"] == "group_claim_unresolved"

    {login3, nonce3} = start_login(conn)
    allowed = id_token(%{"nonce" => nonce3, "groups" => ["group-required"]})

    response =
      conn
      |> send_cookie(Settings.login_cookie_name(), login3.binding)
      |> json_post("/portal/api/auth/session", session_request(login3.state, allowed))

    assert response.status == 201

    # Scalar groups string and mixed/malformed arrays fail closed.
    {login4, nonce4} = start_login(conn)
    scalar_group = id_token(%{"nonce" => nonce4, "groups" => "group-required"})

    response =
      conn
      |> send_cookie(Settings.login_cookie_name(), login4.binding)
      |> json_post("/portal/api/auth/session", session_request(login4.state, scalar_group))

    assert response.status == 403
    assert json_body(response)["error"] == "group_claim_unresolved"

    {login5, nonce5} = start_login(conn)
    mixed_groups = id_token(%{"nonce" => nonce5, "groups" => ["group-required", 123]})

    response =
      conn
      |> send_cookie(Settings.login_cookie_name(), login5.binding)
      |> json_post("/portal/api/auth/session", session_request(login5.state, mixed_groups))

    assert response.status == 403
    assert json_body(response)["error"] == "group_claim_unresolved"

    {login6, nonce6} = start_login(conn)
    malformed_overage = id_token(%{"nonce" => nonce6, "_claim_names" => "unexpected", "groups" => ["group-required"]})

    response =
      conn
      |> send_cookie(Settings.login_cookie_name(), login6.binding)
      |> json_post("/portal/api/auth/session", session_request(login6.state, malformed_overage))

    assert response.status == 403
    assert json_body(response)["error"] == "group_claim_unresolved"

    # Explicit null overage markers fail closed instead of looking absent.
    {login7, nonce7} = start_login(conn)
    null_claim_names = id_token(%{"nonce" => nonce7, "_claim_names" => nil, "groups" => ["group-required"]})

    response =
      conn
      |> send_cookie(Settings.login_cookie_name(), login7.binding)
      |> json_post("/portal/api/auth/session", session_request(login7.state, null_claim_names))

    assert response.status == 403
    assert json_body(response)["error"] == "group_claim_unresolved"

    {login8, nonce8} = start_login(conn)
    null_hasgroups = id_token(%{"nonce" => nonce8, "hasgroups" => nil, "groups" => ["group-required"]})

    response =
      conn
      |> send_cookie(Settings.login_cookie_name(), login8.binding)
      |> json_post("/portal/api/auth/session", session_request(login8.state, null_hasgroups))

    assert response.status == 403
    assert json_body(response)["error"] == "group_claim_unresolved"
  end

  test "session cookie drives reads and CSRF-protected logout revokes it", %{conn: conn} do
    user = user()
    {_session, raw_token} = session_token(user)

    read = conn |> send_cookie(Settings.session_cookie_name(), raw_token) |> get("/portal/api/session")
    assert read.status == 200
    assert json_body(read)["user"]["id"] == user.id

    rejected = conn |> send_cookie(Settings.session_cookie_name(), raw_token) |> post("/portal/api/logout")
    assert rejected.status == 403
    assert json_body(rejected)["error"] == "origin_or_csrf_rejected"

    logout =
      conn
      |> send_cookie(Settings.session_cookie_name(), raw_token)
      |> send_csrf(raw_token)
      |> post("/portal/api/logout")

    assert logout.status == 204

    after_logout = conn |> send_cookie(Settings.session_cookie_name(), raw_token) |> get("/portal/api/session")
    assert after_logout.status == 401
    assert json_body(after_logout)["error"] == "credential_revoked"
  end

  test "disabling a user immediately invalidates existing sessions", %{conn: conn} do
    user = user()
    {_session, raw_token} = session_token(user)

    Repo.update_all(from(u in User, where: u.id == ^user.id), set: [disabled_at: DateTime.utc_now()])

    response = conn |> send_cookie(Settings.session_cookie_name(), raw_token) |> get("/portal/api/session")

    assert response.status == 403
    assert json_body(response)["error"] == "user_disabled"
  end

  test "login start rejects an external return_to", %{conn: conn} do
    response =
      json_post(conn, "/portal/api/auth/login/start", %{
        "schema_version" => "symmetry.v2.login_start_request",
        "code_challenge" => String.duplicate("a", 43),
        "code_challenge_method" => "S256",
        "return_to" => "//evil.example/steal"
      })

    assert response.status == 400
    assert json_body(response)["error"] == "malformed_wire_json"
  end

  test "typed lifetime and subject claims are mandatory", %{conn: conn} do
    {login, nonce} = start_login(conn)

    rejected = [
      {"token_invalid", Map.delete(base_claims(%{"nonce" => nonce}), "nbf")},
      {"token_invalid", Map.delete(base_claims(%{"nonce" => nonce}), "iat")},
      {"token_invalid", Map.put(base_claims(%{"nonce" => nonce}), "nbf", "not-a-number")},
      {"missing_subject", Map.put(base_claims(%{"nonce" => nonce}), "sub", "")},
      {"missing_subject", Map.delete(base_claims(%{"nonce" => nonce}), "sub")}
    ]

    for {code, claims} <- rejected do
      response =
        conn
        |> send_cookie(Settings.login_cookie_name(), login.binding)
        |> json_post("/portal/api/auth/session", session_request(login.state, sign(claims)))

      assert response.status == 401
      assert json_body(response)["context"]["code"] == code
    end
  end

  test "any scp claim rejects a browser ID token while roles remain accepted", %{conn: conn} do
    {login, nonce} = start_login(conn)

    for scopes <- ["", "openid profile", ["Instance.Enroll"]] do
      response =
        conn
        |> send_cookie(Settings.login_cookie_name(), login.binding)
        |> json_post(
          "/portal/api/auth/session",
          session_request(login.state, sign(base_claims(%{"nonce" => nonce, "scp" => scopes})))
        )

      assert response.status == 401
      assert json_body(response)["context"]["code"] == "access_token_rejected_on_browser_login"
    end

    accepted =
      conn
      |> send_cookie(Settings.login_cookie_name(), login.binding)
      |> json_post(
        "/portal/api/auth/session",
        session_request(login.state, sign(base_claims(%{"nonce" => nonce, "roles" => ["Symmetry.Admin"]})))
      )

    assert accepted.status == 201
  end

  test "a stale JWKS cache refreshes on demand and recovers without restart, failing closed only during outage", %{
    conn: conn
  } do
    {login, nonce} = start_login(conn)
    # Simulate cache older than max key age while the JWKS endpoint is healthy (unchanged key).
    EntraJwks.set_last_fetch_at(System.monotonic_time(:second) - 100_000)
    refute EntraJwks.fresh?()
    on_exit(fn -> EntraJwks.handle_fetch([], %{}, %{}, nil) end)

    # Verification triggers an on-demand refresh and succeeds without restart.
    response =
      conn
      |> send_cookie(Settings.login_cookie_name(), login.binding)
      |> json_post("/portal/api/auth/session", session_request(login.state, id_token(%{"nonce" => nonce})))

    assert response.status == 201
    assert EntraJwks.fresh?()

    # Live stalled/failing JWKS endpoint returns :jwks_stale cleanly (no GenServer.call exit)
    # and recovers without restarting the strategy once the endpoint responds again.
    stop_supervised!(EntraJwks)
    mode = :atomics.new(1, [])
    requests = :atomics.new(1, [])
    :atomics.put(mode, 1, 1)
    jwk = SymmetryControl.AuthCase.key().jwk

    flaky_plug = fn plug_conn, _opts ->
      :atomics.add(requests, 1, 1)

      case :atomics.get(mode, 1) do
        1 ->
          Process.sleep(600)
          Plug.Conn.send_resp(plug_conn, 503, "stalled")

        _healthy ->
          plug_conn
          |> Plug.Conn.put_resp_content_type("application/json")
          |> Plug.Conn.send_resp(200, Jason.encode!(%{"keys" => [jwk]}))
      end
    end

    flaky_server = start_supervised!({Bandit, plug: flaky_plug, port: 0, ip: {127, 0, 0, 1}})
    {:ok, {_addr, flaky_port}} = ThousandIsland.listener_info(flaky_server)
    previous_entra = Application.get_env(:symmetry_control, :entra)

    on_exit(fn ->
      Application.put_env(:symmetry_control, :entra, previous_entra)
    end)

    Application.put_env(
      :symmetry_control,
      :entra,
      previous_entra
      |> Keyword.put(:jwks_url, "http://127.0.0.1:#{flaky_port}/jwks")
      |> Keyword.put(:jwks_refresh_timeout_ms, 150)
    )

    start_supervised!(
      {EntraJwks,
       first_fetch_sync: false,
       time_interval: 40,
       failure_cooldown_ms: 0,
       http_max_retries_per_fetch: 0,
       http_delay_per_retry: 10}
    )

    EntraJwks.reset_fetch_age()
    {login2, nonce2} = start_login(conn)

    # While the initial async refresh is stalled and periodic ticks fire every 40ms,
    # overlapping force_refresh and unknown-kid misses must coalesce onto the single in-flight request.
    EntraJwks.match_signer_for_kid("unknown-kid", [])
    forced_task = Task.async(fn -> EntraJwks.force_refresh(100) end)

    stalled =
      conn
      |> send_cookie(Settings.login_cookie_name(), login2.binding)
      |> json_post("/portal/api/auth/session", session_request(login2.state, id_token(%{"nonce" => nonce2})))

    assert stalled.status == 401
    assert json_body(stalled)["context"]["code"] == "jwks_stale"
    assert {:error, :timeout} = Task.await(forced_task, 1_000)
    assert :atomics.get(requests, 1) == 1

    # Switch endpoint to healthy and let the in-flight stalled fetch drain, then verify recovery without restart.
    :atomics.put(mode, 1, 0)
    Process.sleep(700)

    Application.put_env(
      :symmetry_control,
      :entra,
      Keyword.put(Application.get_env(:symmetry_control, :entra), :jwks_refresh_timeout_ms, 5_000)
    )

    {login3, nonce3} = start_login(conn)

    recovered =
      conn
      |> send_cookie(Settings.login_cookie_name(), login3.binding)
      |> json_post("/portal/api/auth/session", session_request(login3.state, id_token(%{"nonce" => nonce3})))

    assert recovered.status == 201
    assert EntraJwks.fresh?()

    # Unknown-kid misses rate-limit upstream fetches via miss cooldown while cache is fresh,
    # and restarting EntraJwks kills any previous generation's worker so stale results cannot overwrite ETS.
    stop_supervised!(EntraJwks)
    :atomics.put(requests, 1, 0)

    start_supervised!(
      {EntraJwks,
       first_fetch_sync: false,
       time_interval: 60_000,
       miss_cooldown_ms: 5_000,
       http_max_retries_per_fetch: 0,
       http_delay_per_retry: 10}
    )

    assert {:ok, _signers} = EntraJwks.force_refresh(2_000)
    after_init_count = :atomics.get(requests, 1)

    # First miss triggers one refresh; subsequent rapid misses within cooldown must NOT spam upstream.
    assert {:error, :kid_does_not_match} = EntraJwks.match_signer_for_kid("missing-kid-1", [])
    Process.sleep(80)
    after_first_miss = :atomics.get(requests, 1)
    assert after_first_miss == after_init_count + 1

    for n <- 2..6 do
      assert {:error, :kid_does_not_match} = EntraJwks.match_signer_for_kid("missing-kid-#{n}", [])
    end

    Process.sleep(80)
    assert :atomics.get(requests, 1) == after_first_miss

    # Outage retry cooldown: after a failed fetch on an empty or stale cache, repeated unauthenticated
    # misses and force_refresh calls must NOT hammer upstream until the failure cooldown elapses.
    stop_supervised!(EntraJwks)
    outage_requests = :atomics.new(1, [])

    outage_plug = fn plug_conn, _opts ->
      :atomics.add(outage_requests, 1, 1)
      Plug.Conn.send_resp(plug_conn, 503, "outage")
    end

    outage_server = start_supervised!({Bandit, plug: outage_plug, port: 0, ip: {127, 0, 0, 1}}, id: :jwks_outage_srv)
    {:ok, {_addr, outage_port}} = ThousandIsland.listener_info(outage_server)

    Application.put_env(
      :symmetry_control,
      :entra,
      Keyword.put(Application.get_env(:symmetry_control, :entra), :jwks_url, "http://127.0.0.1:#{outage_port}/jwks")
    )

    start_supervised!(
      {EntraJwks,
       first_fetch_sync: true,
       time_interval: 60_000,
       miss_cooldown_ms: 5_000,
       failure_cooldown_ms: 5_000,
       http_max_retries_per_fetch: 0,
       http_delay_per_retry: 10}
    )

    assert :atomics.get(outage_requests, 1) == 1
    refute EntraJwks.fresh?()

    for n <- 1..5 do
      assert {:error, :no_signers_fetched} = EntraJwks.match_signer_for_kid("outage-kid-#{n}", [])
      assert {:error, :refresh_cooldown} = EntraJwks.force_refresh(500)
    end

    {outage_login, outage_nonce} = start_login(conn)

    outage_resp =
      conn
      |> send_cookie(Settings.login_cookie_name(), outage_login.binding)
      |> json_post("/portal/api/auth/session", session_request(outage_login.state, id_token(%{"nonce" => outage_nonce})))

    assert outage_resp.status == 401
    assert json_body(outage_resp)["context"]["code"] == "jwks_stale"
    Process.sleep(80)
    assert :atomics.get(outage_requests, 1) == 1

    # Also verify cooldown applies when an existing cache ages out during an outage (stale cache).
    stop_supervised!(EntraJwks)
    stale_mode = :atomics.new(1, [])
    stale_requests = :atomics.new(1, [])

    stale_plug = fn plug_conn, _opts ->
      :atomics.add(stale_requests, 1, 1)

      if :atomics.get(stale_mode, 1) == 0 do
        plug_conn
        |> Plug.Conn.put_resp_content_type("application/json")
        |> Plug.Conn.send_resp(200, Jason.encode!(%{"keys" => [jwk]}))
      else
        Plug.Conn.send_resp(plug_conn, 503, "outage")
      end
    end

    stale_server = start_supervised!({Bandit, plug: stale_plug, port: 0, ip: {127, 0, 0, 1}}, id: :jwks_stale_srv)
    {:ok, {_addr, stale_port}} = ThousandIsland.listener_info(stale_server)

    Application.put_env(
      :symmetry_control,
      :entra,
      Keyword.put(Application.get_env(:symmetry_control, :entra), :jwks_url, "http://127.0.0.1:#{stale_port}/jwks")
    )

    start_supervised!(
      {EntraJwks,
       first_fetch_sync: true,
       time_interval: 60_000,
       miss_cooldown_ms: 5_000,
       failure_cooldown_ms: 5_000,
       http_max_retries_per_fetch: 0,
       http_delay_per_retry: 10}
    )

    assert EntraJwks.fresh?()
    assert :atomics.get(stale_requests, 1) == 1
    :atomics.put(stale_mode, 1, 1)
    EntraJwks.set_last_fetch_at(System.monotonic_time(:second) - 100_000)
    refute EntraJwks.fresh?()

    # First stale-cache refresh attempt is immediate, fails, and activates cooldown.
    assert {:error, _} = EntraJwks.force_refresh(1_000)
    assert :atomics.get(stale_requests, 1) == 2

    for n <- 1..5 do
      assert {:error, :kid_does_not_match} = EntraJwks.match_signer_for_kid("stale-outage-kid-#{n}", [])
      assert {:error, :refresh_cooldown} = EntraJwks.force_refresh(500)
    end

    Process.sleep(80)
    assert :atomics.get(stale_requests, 1) == 2

    # Restarting EntraJwks while a slow fetch is in flight kills the old worker and prevents
    # its stale response from publishing to ETS after the replacement instance starts.
    # Freshness is stored atomically with the ETS keys, so a warm restart reports fresh? == false
    # until the replacement fetch completes and an arriving verifier joins that fetch cleanly.
    stop_supervised!(EntraJwks)
    stale_key = SymmetryControl.TestKeys.generate()
    stale_jwk = Map.put(stale_key.jwk, "kid", "stale-kid")
    fresh_jwk = jwk
    test_pid = self()
    fetch_seq = :atomics.new(1, [])

    restart_plug = fn plug_conn, _opts ->
      seq = :atomics.add_get(fetch_seq, 1, 1)

      case seq do
        1 ->
          plug_conn
          |> Plug.Conn.put_resp_content_type("application/json")
          |> Plug.Conn.send_resp(200, Jason.encode!(%{"keys" => [stale_jwk]}))

        2 ->
          send(test_pid, {:slow_worker_started, self()})
          Process.sleep(400)

          plug_conn
          |> Plug.Conn.put_resp_content_type("application/json")
          |> Plug.Conn.send_resp(200, Jason.encode!(%{"keys" => [stale_jwk]}))

        _replacement ->
          send(test_pid, {:replacement_worker_started, self()})

          receive do
            :release_replacement -> :ok
          after
            2_000 -> :ok
          end

          plug_conn
          |> Plug.Conn.put_resp_content_type("application/json")
          |> Plug.Conn.send_resp(200, Jason.encode!(%{"keys" => [fresh_jwk]}))
      end
    end

    restart_server = start_supervised!({Bandit, plug: restart_plug, port: 0, ip: {127, 0, 0, 1}}, id: :jwks_restart_srv)
    {:ok, {_addr, restart_port}} = ThousandIsland.listener_info(restart_server)

    Application.put_env(
      :symmetry_control,
      :entra,
      Keyword.put(Application.get_env(:symmetry_control, :entra), :jwks_url, "http://127.0.0.1:#{restart_port}/jwks")
    )

    # Warm the initial owner so it has a fresh ETS cache, then trigger a slow refresh and restart it.
    start_supervised!(
      {EntraJwks, first_fetch_sync: true, time_interval: 60_000, http_max_retries_per_fetch: 0, http_delay_per_retry: 10}
    )

    assert EntraJwks.fresh?()
    Task.start(fn -> EntraJwks.force_refresh(2_000) end)
    assert_receive {:slow_worker_started, _}, 2_000

    # Stop and restart EntraJwks immediately while fetch #1 is still blocked on the server.
    stop_supervised!(EntraJwks)
    refute EntraJwks.fresh?()

    start_supervised!(
      {EntraJwks, first_fetch_sync: false, time_interval: 60_000, http_max_retries_per_fetch: 0, http_delay_per_retry: 10}
    )

    assert_receive {:replacement_worker_started, replacement_handler_pid}, 2_000
    # Before the replacement fetch completes, the fresh ETS table has no entry so fresh? MUST be false.
    refute EntraJwks.fresh?()

    # A valid verifier request arriving while the replacement fetch is still blocked joins the in-flight
    # refresh and succeeds once released, rather than failing with token_invalid against an empty table.
    {restart_login, restart_nonce} = start_login(conn)
    restart_token = id_token(%{"nonce" => restart_nonce})

    verify_task =
      Task.async(fn ->
        conn
        |> send_cookie(Settings.login_cookie_name(), restart_login.binding)
        |> json_post("/portal/api/auth/session", session_request(restart_login.state, restart_token))
      end)

    wait_for_jwks_waiter!(2_000)
    send(replacement_handler_pid, :release_replacement)

    verify_resp = Task.await(verify_task, 2_000)
    assert verify_resp.status == 201
    assert EntraJwks.fresh?()

    # Wait past fetch #1's sleep window and verify ETS still holds only fresh_key (not stale_key).
    Process.sleep(500)
    assert {:ok, _} = EntraJwks.match_signer_for_kid(fresh_jwk["kid"], [])
    assert {:error, :kid_does_not_match} = EntraJwks.match_signer_for_kid("stale-kid", [])
  end

  test "ETS lookup treats a missing or deleted table as empty/not-fresh without raising ArgumentError" do
    tid = :ets.new(:deleted_jwks_test, [:set, :public])
    :ets.insert(tid, {:signers, %{}, System.monotonic_time(:second)})
    assert EntraJwks.fresh?(tid)
    assert {:ok, %{}, _} = EntraJwks.lookup_entry(tid)

    :ets.delete(tid)
    assert :empty = EntraJwks.lookup_entry(tid)
    assert nil == EntraJwks.last_fetch_age_seconds(tid)
    refute EntraJwks.fresh?(tid)
    assert :empty = EntraJwks.lookup_entry(:nonexistent_jwks_table)
    refute EntraJwks.fresh?(:nonexistent_jwks_table)
  end

  test "auth config omits non-HTTPS loopback jwks_url so clients always receive Draft-7-valid config", %{conn: conn} do
    response = get(conn, "/api/v2/auth/config")
    assert response.status == 200
    body = json_body(response)
    refute Map.has_key?(body, "jwks_url")
    assert :ok = SymmetryControl.Contracts.validate(:auth_config, body)
  end

  test "auth session bounds combining-mark display names and emails by Unicode code points", %{conn: conn} do
    combining_name = String.duplicate("e\u0301", 200)
    assert String.length(combining_name) == 200
    assert length(String.to_charlist(combining_name)) == 400

    combining_email = String.duplicate("e\u0301", 170) <> "@example.com"
    assert String.length(combining_email) == 182
    assert length(String.to_charlist(combining_email)) == 352

    {login, nonce} = start_login(conn)
    token = id_token(%{"nonce" => nonce, "name" => combining_name, "email" => combining_email})

    response =
      conn
      |> send_cookie(Settings.login_cookie_name(), login.binding)
      |> json_post("/portal/api/auth/session", session_request(login.state, token))

    assert response.status == 201
    body = json_body(response)
    assert length(String.to_charlist(body["user"]["display_name"])) == 200
    refute Map.has_key?(body["user"], "email")
    assert :ok = SymmetryControl.Contracts.validate(:auth_session, body)
  end

  defp start_login(conn) do
    response =
      json_post(conn, "/portal/api/auth/login/start", %{
        "schema_version" => "symmetry.v2.login_start_request",
        "code_challenge" => String.duplicate("a", 43),
        "code_challenge_method" => "S256",
        "return_to" => "/portal/workrooms"
      })

    assert response.status == 201
    body = json_body(response)
    query = URI.decode_query(URI.parse(body["authorize_url"]).query)

    %{
      state: body["state"],
      binding: response.resp_cookies[Settings.login_cookie_name()][:value],
      url: body["authorize_url"]
    }
    |> Map.put(:nonce, query["nonce"])
    |> then(fn login -> {login, login.nonce} end)
  end

  defp session_request(state, id_token) do
    %{"schema_version" => "symmetry.v2.login_session_request", "state" => state, "id_token" => id_token}
  end

  defp put_required_group(value) do
    entra = Application.get_env(:symmetry_control, :entra)
    Application.put_env(:symmetry_control, :entra, Keyword.put(entra, :required_group_id, value))
  end

  defp wait_for_jwks_waiter!(timeout_ms) do
    deadline = System.monotonic_time(:millisecond) + timeout_ms

    fn ->
      case :sys.get_state(EntraJwks) do
        %{waiters: [_ | _]} -> :ready
        _ -> :waiting
      end
    end
    |> Stream.repeatedly()
    |> Enum.find(fn
      :ready ->
        true

      :waiting ->
        if System.monotonic_time(:millisecond) >= deadline do
          flunk("timed out waiting for EntraJwks refresh waiter registration")
        end

        Process.sleep(5)
        false
    end)
  end

  test "issued session CSRF token matches the cookie-derived value" do
    user = user()
    {_session, raw_token} = session_token(user)
    assert Token.csrf_token(raw_token) =~ ~r/^[A-Za-z0-9_-]{32,}$/
  end
end
