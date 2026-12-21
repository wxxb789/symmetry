defmodule SymmetryControl.CutoverRunbookSqlTest do
  use SymmetryControl.DataCase, async: false

  alias SymmetryControl.Repo

  test "every PostgreSQL diagnostic query in docs/runbooks/deployment.md §11.1 executes cleanly" do
    runbook_path = Path.expand("../../docs/runbooks/deployment.md", __DIR__)
    content = File.read!(runbook_path)

    [_, step3_and_after] = String.split(content, "#### Step 3", parts: 2)
    [step3_section | _] = String.split(step3_and_after, "#### Step 4", parts: 2)

    [_, sql_block] = Regex.run(~r/```sql\s*(.*?)\s*```/s, step3_section)

    statements =
      sql_block
      |> String.split(";")
      |> Enum.map(&String.trim/1)
      |> Enum.reject(&(&1 == ""))

    assert length(statements) == 8

    for stmt <- statements do
      assert {:ok, %Postgrex.Result{}} = Repo.query(stmt, [])
    end
  end
end
