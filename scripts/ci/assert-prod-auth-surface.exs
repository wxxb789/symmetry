routes = SymmetryControlWeb.Router.__routes__() |> Enum.map(& &1.path)

if Code.ensure_loaded?(SymmetryControlWeb.DevAuthController) do
  raise "dev/test auth controller is present in a production build"
end

if Enum.any?(routes, &String.contains?(&1, "dev-login")) do
  raise "dev/test auth route is present in a production build"
end

unless Enum.any?(routes, &String.starts_with?(&1, "/api/v1")) do
  raise "the /api/v1 retirement route is missing"
end

IO.puts("prod auth surface: dev bypass absent; /api/v1 retired catch-all present")
