contracts_dir =
  System.get_env("SYMMETRY_CONTRACTS_DIR") ||
    Path.expand("../contracts", File.cwd!())

# `conformance.ts` asks the compiled router for its own route table instead of re-parsing
# `router.ex`; nothing else in this script is needed for that answer.
case System.get_env("SYMMETRY_ROUTE_DUMP") do
  nil ->
    :ok

  output ->
    routes =
      for %{verb: verb, path: path} <-
            Phoenix.Router.routes(SymmetryControlWeb.Router),
          verb in [:get, :post, :put, :patch, :delete] do
        method = verb |> Atom.to_string() |> String.upcase()
        sample_path = Regex.replace(~r/(:|\*)[a-z_]+/, path, "sample")

        pipes =
          case Phoenix.Router.route_info(SymmetryControlWeb.Router, method, sample_path, "localhost") do
            %{pipe_through: list} when is_list(list) -> Enum.map(list, &Atom.to_string/1)
            _ -> []
          end

        %{
          method: method,
          path: path,
          pipe_through: pipes
        }
      end

    File.write!(output, Jason.encode!(routes))
    System.halt(0)
end

case SymmetryControl.Contracts.verify_corpus(contracts_dir) do
  :ok ->
    IO.puts(
      "elixir contracts: #{SymmetryControl.Contracts.schema_count(contracts_dir)} schemas, corpus ok"
    )

  {:error, problems} ->
    Enum.each(problems, &IO.puts(:stderr, "elixir contracts: #{&1}"))
    System.halt(1)
end

case System.get_env("SYMMETRY_CORPUS_VERDICTS") do
  nil ->
    :ok

  output ->
    verdicts = SymmetryControl.Contracts.corpus_verdicts(contracts_dir)
    File.write!(output, Jason.encode!(verdicts))
    IO.puts("elixir contracts: wrote #{map_size(verdicts)} corpus verdicts")
end
