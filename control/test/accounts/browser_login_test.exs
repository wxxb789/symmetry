defmodule SymmetryControlWeb.BrowserLoginTest do
  @moduledoc "The server-bound PKCE browser login."
  use SymmetryControlWeb.ConnCase

  alias SymmetryControl.Accounts
  alias SymmetryControl.EntraStub
  alias SymmetryControl.Settings

  setup do
    EntraStub.ensure_jwks!()
  end

  @challenge String.duplicate("c", 43)

  defp start(attrs \\ %{}) do
    body =
      Map.merge(
        %{schema_version: "symmetry.v2.login_start_request", code_challenge: @challenge, code_challenge_method: "S256"},
        attrs
      )

    json_post(api_conn(), "/portal/api/auth/login/start", body)
  end

  defp started do
    response = start()
    %{"state" => state, "authorize_url" => url} = json_response(response, 201)
    %{"nonce" => nonce} = url |> URI.parse() |> Map.fetch!(:query) |> URI.decode_query()
    %{state: state, nonce: nonce, binding: response.resp_cookies[Settings.login_cookie_name()].value}
  end

  defp finish(login, nonce, binding) do
    conn =
      if binding,
        do: put_req_header(api_conn(), "cookie", "#{Settings.login_cookie_name()}=#{binding}"),
        else: api_conn()

    json_post(conn, "/portal/api/auth/session", %{
      schema_version: "symmetry.v2.login_session_request",
      state: login.state,
      id_token: EntraStub.id_token(%{"nonce" => nonce})
    })
  end

  test "a completed login returns the session, its CSRF token and a session cookie" do
    login = started()
    response = finish(login, login.nonce, login.binding)

    assert %{"schema_version" => "symmetry.v2.auth_session", "csrf_token" => csrf, "user" => %{"id" => _}} =
             json_response(response, 201)

    assert "sym_sess_" <> _ = token = response.resp_cookies[Settings.session_cookie_name()].value
    assert csrf == Accounts.Token.csrf_token(token)
    assert {:ok, _} = Accounts.authenticate_session(token)

    assert %{"error" => "login_transaction_consumed"} =
             login |> finish(login.nonce, login.binding) |> json_response(401)
  end

  test "a login is refused without the nonce and browser binding it was started with" do
    login = started()

    refusals = [
      {"another-nonce", login.binding, "nonce_mismatch"},
      {login.nonce, nil, "browser_binding_mismatch"},
      {login.nonce, "another-binding", "browser_binding_mismatch"}
    ]

    for {nonce, binding, error} <- refusals do
      assert %{"error" => ^error} = login |> finish(nonce, binding) |> json_response(401)
    end

    # A refused attempt does not consume the transaction.
    assert login |> finish(login.nonce, login.binding) |> json_response(201)
  end

  test "return_to must be a local path" do
    for return_to <- ["https://evil.example/portal", "//evil.example", "/\\evil.example"] do
      assert %{"error" => "malformed_wire_json"} = %{return_to: return_to} |> start() |> json_response(400)
    end

    assert %{return_to: "/portal/board"} |> start() |> json_response(201)
  end

  test "starting a login prunes expired and long-consumed transactions only" do
    ago = &DateTime.shift(DateTime.utc_now(), second: -&1)

    seed = fn expires_at, consumed_at ->
      insert!("auth_login_transactions", %{
        state_hash: :crypto.strong_rand_bytes(32),
        nonce_hash: "n",
        browser_binding_hash: "b",
        code_challenge: @challenge,
        expires_at: expires_at,
        consumed_at: consumed_at
      })
    end

    expired = seed.(ago.(7_200), nil)
    stale = seed.(ago.(-300), ago.(7_200))
    active = seed.(ago.(-300), nil)
    recently_consumed = seed.(ago.(60), ago.(60))

    {:ok, _} = Accounts.start_login(@challenge, nil)

    remaining = MapSet.new(rows("auth_login_transactions"), & &1.id)
    assert MapSet.subset?(MapSet.new([active, recently_consumed]), remaining)
    assert MapSet.disjoint?(MapSet.new([expired, stale]), remaining)
  end
end
