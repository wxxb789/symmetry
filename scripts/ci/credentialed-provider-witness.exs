# Invoked only by credentialed-provider-witness.py; see its --help for prerequisites.
# This is an opt-in real-provider acceptance witness, not an ExUnit/mock test.

Code.require_file("credentialed-provider-witness-policy.exs", __DIR__)
Code.require_file("credentialed-provider-witness-phases.exs", __DIR__)

defmodule CredentialedProviderWitness do
  alias CredentialedProviderWitness.{Phases, Policy}
  alias SymmetryControl.Integrations.ProviderAccess
  alias SymmetryControl.Repo

  def run!(phase, directory) do
    Policy.ensure!(
      System.get_env("SYMMETRY_CREDENTIALED_PROVIDER_WITNESS") == "approved-fixture-only",
      "opt_in_required"
    )

    Policy.ensure!(Mix.env() == :test, "test_environment_required")
    # Prevent arbitrary dependency/driver failures from logging raw request context.
    :logger.remove_handler(:default)
    config = Policy.read!(Path.join(directory, "input.json"))
    Policy.validate_config!(config)
    repo = Repo.config()

    Policy.ensure!(
      repo[:port] == 55436 and repo[:database] == "symmetry_0006h_test" and
        repo[:hostname] in ["localhost", "127.0.0.1"],
      "isolated_database_required"
    )

    Application.put_env(
      :symmetry_control,
      Repo,
      repo |> Keyword.put(:pool, DBConnection.ConnectionPool) |> Keyword.put(:pool_size, 8)
    )

    Application.put_env(
      :symmetry_control,
      :integration_http_client,
      CredentialedProviderWitness.HTTP
    )

    Application.put_env(:symmetry_control, :integration_providers,
      github: SymmetryControl.Integrations.Providers.GitHub
    )

    Application.put_env(
      :symmetry_control,
      :integration_auth_provider,
      SymmetryControl.Integrations.Auth
    )

    Application.put_env(
      :symmetry_control,
      :integration_command_runner,
      SymmetryControl.Integrations.Command
    )

    Application.put_env(:symmetry_control, :integrations,
      provider_action_recovery_interval_ms: 500,
      provider_action_timeout_ms: 30_000
    )

    Application.put_env(
      :symmetry_control,
      :orchestration,
      Application.get_env(:symmetry_control, :orchestration, [])
      |> Keyword.put(:lease_duration_ms, 900_000)
    )

    {:ok, _} = Application.ensure_all_started(:ecto_sql)
    {:ok, _} = Application.ensure_all_started(:postgrex)
    {:ok, _} = Application.ensure_all_started(:phoenix)
    {:ok, _} = Application.ensure_all_started(:inets)
    {:ok, _} = Application.ensure_all_started(:ssl)
    {:ok, _} = Repo.start_link()

    {:ok, _} =
      Supervisor.start_link([{Phoenix.PubSub, name: SymmetryControl.PubSub}],
        strategy: :one_for_one
      )

    {:ok, _} = SymmetryControlWeb.Endpoint.start_link()
    controller = self()

    {:ok, _} =
      Agent.start_link(
        fn ->
          %{
            directory: directory,
            config: config,
            phase: phase,
            controller: controller,
            context: nil,
            authorizations: %{},
            hold: nil
          }
        end,
        name: __MODULE__.State
      )

    Policy.preflight_invocation!(phase, config)
    if phase == "recover", do: Phases.recovery_before_start!()
    {:ok, _} = ProviderAccess.start_link()

    case phase do
      "setup" ->
        Phases.setup!(config)

      "timeout" ->
        Phases.held_update!("timeout")

      "crash" ->
        Phases.held_update!("crash")

      "recover" ->
        Phases.recover!()
        Phases.verify_read_only_probe!(phase)

      "finish" ->
        Phases.verify_read_only_probe!(phase)
        Phases.finish!()

      _ ->
        Policy.fail!("invalid_phase")
    end

    Policy.snapshot!(phase)

    Policy.write!("phase-#{phase}.json", %{
      status: "passed",
      phase: phase,
      surface: "Control broker standalone Linux BEAM",
      pid: System.pid(),
      binding: Policy.receipt_binding()
    })
  end

  defdelegate transport_context(), to: Policy
  defdelegate invocation_authorizations(config, state), to: Policy
  defdelegate authorize_pending_intents!(intents, authorizations), to: Policy
  defdelegate authorize_intent!(intent, authorization), to: Policy
  defdelegate authorize_request!(method), to: Policy
  defdelegate audit!(method, uri, result, request_body), to: Policy
  defdelegate safe_diagnostic(error, stacktrace), to: Policy
end

try do
  case System.argv() do
    [phase, directory] -> CredentialedProviderWitness.run!(phase, directory)
    _ -> raise "invalid_witness_arguments"
  end
rescue
  error ->
    reason =
      case error do
        %{__struct__: CredentialedProviderWitness.Failure, code: code} when is_binary(code) ->
          if Regex.match?(~r/\A[a-z_]+\z/, code), do: code, else: "witness_phase_failed"

        _ ->
          "witness_phase_failed"
      end

    IO.puts(
      :stderr,
      Jason.encode!(%{
        status: "failed",
        reason: reason,
        diagnostic: CredentialedProviderWitness.safe_diagnostic(error, __STACKTRACE__)
      })
    )

    System.halt(1)
catch
  _, _ ->
    IO.puts(:stderr, "{\"status\":\"failed\",\"reason\":\"witness_phase_failed\"}")
    System.halt(1)
end
