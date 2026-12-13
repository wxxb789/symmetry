contracts_dir =
  System.get_env("SYMMETRY_CONTRACTS_DIR") ||
    Path.expand("../contracts", File.cwd!())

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
