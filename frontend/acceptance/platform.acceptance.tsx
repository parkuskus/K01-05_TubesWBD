import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { afterAll, afterEach, beforeAll, beforeEach, expect, it, vi } from "vitest";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { ReactNode } from "react";
import { AuthProvider, useAuth } from "@/components/auth-provider";
import { UsersWorkspace } from "@/components/users-workspace";
import { GroupWorkspace, GroupsWorkspace } from "@/components/groups-workspace";
import { ConnectionsWorkspace } from "@/components/connections-workspace";
import type { PlatformUser } from "@/lib/api/platform";
import {
  LiveSession,
  targetDatabase,
  targetPassword,
  targetPort,
  userPassword,
} from "./live-session";

const push = vi.fn();
vi.mock("next/navigation", () => ({ useRouter: () => ({ push }) }));
let session: LiveSession;
let client: QueryClient;
const prefix = `F10Acceptance${Date.now()}`;

function Ready({ children }: { children: ReactNode }) {
  const auth = useAuth();
  return auth.status === "authenticated" ? children : <p>Waiting for fixture session</p>;
}

function mount(children: ReactNode) {
  client = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  });
  return render(
    <QueryClientProvider client={client}>
      <AuthProvider>
        <Ready>{children}</Ready>
      </AuthProvider>
    </QueryClientProvider>,
  );
}

beforeAll(async () => {
  session = await new LiveSession().login();
  const { users } = await session.call<{ users: PlatformUser[] }>("GET", "/users");
  if (!users.length || users.some((user) => !user.username.startsWith("F10"))) {
    throw new Error("Acceptance only runs on the synthetic F10 platform fixture.");
  }
});

beforeEach(() => {
  vi.stubGlobal("fetch", (input: RequestInfo | URL, init?: RequestInit) =>
    session.forward(String(input), init),
  );
});
afterEach(() => {
  cleanup();
  client?.clear();
  vi.unstubAllGlobals();
});

afterAll(async () => {
  // Remove only records created by this run, including after a failed assertion.
  const { groups } = await session.call<{ groups: { id: string; name: string }[] }>(
    "GET",
    "/groups",
  );
  for (const group of groups.filter((item) => item.name.startsWith(prefix))) {
    await session.call("DELETE", `/groups/${group.id}`);
  }
  const { connections } = await session.call<{ connections: { id: string; name: string }[] }>(
    "GET",
    "/connections",
  );
  for (const connection of connections.filter((item) => item.name.startsWith(prefix))) {
    await session.call("DELETE", `/connections/${connection.id}`);
  }
  const { users } = await session.call<{ users: PlatformUser[] }>("GET", "/users");
  for (const person of users.filter((item) => item.username.startsWith(prefix))) {
    await session.call("DELETE", `/users/${person.id}`);
  }
});

async function saved() {
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
}

async function account(username: string) {
  const { users } = await session.call<{ users: PlatformUser[] }>("GET", "/users");
  const user = users.find((user) => user.username === username);
  if (!user) throw new Error("Created acceptance account was not persisted.");
  return user;
}

it("persists user CRUD, role and password forms; revokes the old password session", async () => {
  const user = userEvent.setup();
  const name = `${prefix}User`;
  mount(<UsersWorkspace />);
  await user.click(await screen.findByRole("button", { name: "Tambah pengguna" }));
  await user.type(screen.getByLabelText("Username"), name);
  await user.type(screen.getByLabelText("Password"), userPassword);
  await user.click(screen.getByRole("button", { name: "Simpan" }));
  await saved();
  const created = await account(name);
  await user.type(screen.getByRole("searchbox", { name: "Cari pengguna" }), name);
  await user.click(screen.getByRole("button", { name: "Ubah nama" }));
  await user.clear(screen.getByLabelText("Username"));
  await user.type(screen.getByLabelText("Username"), name + "Renamed");
  await user.click(screen.getByRole("button", { name: "Simpan" }));
  await saved();
  expect((await account(name + "Renamed")).id).toBe(created.id);
  await user.click(screen.getByRole("button", { name: "Jadikan admin" }));
  await user.click(
    within(screen.getByRole("dialog")).getByRole("button", { name: "Jadikan admin" }),
  );
  await saved();
  expect((await account(name + "Renamed")).is_platform_admin).toBe(true);
  await user.click(screen.getByRole("button", { name: "Cabut admin" }));
  await user.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Cabut admin" }));
  await saved();
  expect((await account(name + "Renamed")).is_platform_admin).toBe(false);
  const oldSession = await new LiveSession().login(name + "Renamed", userPassword);
  await user.click(screen.getByRole("button", { name: "Password" }));
  await user.type(screen.getByLabelText("Password baru"), userPassword + "-changed");
  await user.click(
    within(screen.getByRole("dialog")).getByRole("button", { name: "Ganti password" }),
  );
  await saved();
  await expect(oldSession.call("GET", "/auth/me")).rejects.toMatchObject({ status: 401 });
  await expect(new LiveSession().login(name + "Renamed", userPassword)).rejects.toMatchObject({
    status: 401,
  });
  await new LiveSession().login(name + "Renamed", userPassword + "-changed");
  await user.click(screen.getByRole("button", { name: "Hapus" }));
  expect((await account(name + "Renamed")).id).toBe(created.id);
  await user.click(screen.getByRole("button", { name: "Hapus pengguna" }));
  await saved();
  const { users } = await session.call<{ users: PlatformUser[] }>("GET", "/users");
  expect(users.some((item) => item.id === created.id)).toBe(false);
});

it("persists group/member/leader/grant CRUD and protects the current leader", async () => {
  const user = userEvent.setup();
  const member = await session.call<{ id: string }>("POST", "/users", {
    username: prefix + "Member",
    password: userPassword,
  });
  const replacement = await session.call<{ id: string }>("POST", "/users", {
    username: prefix + "Replacement",
    password: userPassword,
  });
  const { connections } = await session.call<{ connections: { id: string }[] }>(
    "GET",
    "/connections",
  );
  const databaseID = connections[0].id;
  const view = mount(<GroupsWorkspace />);
  await user.click(await screen.findByRole("button", { name: "Tambah grup" }));
  await user.type(screen.getByLabelText("Nama grup"), prefix + "Group");
  await user.click(screen.getByRole("button", { name: "Simpan" }));
  await saved();
  const link = await screen.findByRole("link", { name: prefix + "Group" });
  const id = link.getAttribute("href")!.split("/").at(-1)!;
  view.unmount();
  client.clear();
  mount(<GroupWorkspace id={id} />);
  await user.click(await screen.findByRole("button", { name: "Ubah nama" }));
  await user.clear(screen.getByLabelText("Nama grup"));
  await user.type(screen.getByLabelText("Nama grup"), prefix + "RenamedGroup");
  await user.click(screen.getByRole("button", { name: "Simpan" }));
  await saved();
  for (const person of [member, replacement]) {
    await user.click(screen.getByRole("button", { name: "Tambah anggota" }));
    await user.selectOptions(screen.getByLabelText("Pengguna"), person.id);
    await user.click(screen.getByRole("button", { name: "Simpan" }));
    await saved();
  }
  await user.click(screen.getByRole("button", { name: "Tetapkan leader" }));
  await user.selectOptions(screen.getByLabelText("Leader"), member.id);
  await user.click(
    within(screen.getByRole("dialog")).getByRole("button", { name: "Tetapkan leader" }),
  );
  await saved();
  const leaderRow = screen.getByRole("row", { name: new RegExp(prefix + "Member Leader") });
  expect(within(leaderRow).queryByRole("button", { name: "Hapus anggota" })).toBeNull();
  for (const level of ["1", "2"]) {
    await user.click(screen.getByRole("button", { name: "Atur akses" }));
    await user.selectOptions(screen.getByLabelText("Database"), databaseID);
    await user.selectOptions(screen.getByLabelText("Hak akses"), level);
    await user.click(screen.getByRole("button", { name: "Simpan" }));
    await saved();
    const { grants } = await session.call<{ grants: { database_id: string; level: number }[] }>(
      "GET",
      `/groups/${id}/grants`,
    );
    expect(grants).toContainEqual(
      expect.objectContaining({ database_id: databaseID, level: Number(level) }),
    );
  }
  await user.click(screen.getByRole("button", { name: "Cabut akses" }));
  await user.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Cabut akses" }));
  await saved();
  await user.click(screen.getByRole("button", { name: "Ganti leader" }));
  await user.selectOptions(screen.getByLabelText("Leader"), replacement.id);
  await user.click(
    within(screen.getByRole("dialog")).getByRole("button", { name: "Tetapkan leader" }),
  );
  await saved();
  await user.click(screen.getByRole("button", { name: "Hapus anggota" }));
  await user.click(
    within(screen.getByRole("dialog")).getByRole("button", { name: "Hapus anggota" }),
  );
  await saved();
  const { members } = await session.call<{ members: { id: string }[] }>(
    "GET",
    `/groups/${id}/members`,
  );
  expect(members.map((person) => person.id)).toEqual([replacement.id]);
  await user.click(screen.getByRole("button", { name: "Hapus grup" }));
  await user.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Hapus grup" }));
  await saved();
  await expect(session.call("GET", `/groups/${id}`)).rejects.toMatchObject({ status: 404 });
  for (const person of [member, replacement]) await session.call("DELETE", `/users/${person.id}`);
});

it("persists connection creation, test, credential replacement, repoint and deletion", async () => {
  const user = userEvent.setup();
  const name = prefix + "Connection";
  mount(<ConnectionsWorkspace />);
  await user.click(await screen.findByRole("button", { name: "Tambah database" }));
  await user.type(screen.getByLabelText("Nama koneksi"), name);
  await user.type(screen.getByLabelText("Host"), "127.0.0.1");
  await user.clear(screen.getByLabelText("Port"));
  await user.type(screen.getByLabelText("Port"), String(targetPort));
  await user.type(screen.getByLabelText("Database"), targetDatabase);
  await user.type(screen.getByLabelText("Username"), "platform_app");
  await user.type(screen.getByLabelText("Password"), targetPassword);
  await user.selectOptions(screen.getByLabelText("SSL"), "disable");
  await user.click(screen.getByRole("button", { name: "Simpan koneksi" }));
  await saved();
  await user.type(screen.getByRole("searchbox", { name: "Cari koneksi" }), name);
  await user.click(screen.getByRole("button", { name: "Uji koneksi" }));
  await screen.findByText("Koneksi berhasil.");
  await user.click(screen.getByRole("button", { name: "Edit" }));
  expect((screen.getByLabelText("Password") as HTMLInputElement).value).toBe("");
  await user.clear(screen.getByLabelText("Nama koneksi"));
  await user.type(screen.getByLabelText("Nama koneksi"), name + "Renamed");
  await user.click(screen.getByRole("button", { name: "Simpan koneksi" }));
  await saved();
  await user.click(screen.getByRole("button", { name: "Uji koneksi" }));
  await screen.findByText("Koneksi berhasil.");
  await user.click(screen.getByRole("button", { name: "Edit" }));
  await user.type(screen.getByLabelText("Password"), targetPassword);
  await user.clear(screen.getByLabelText("Host"));
  await user.type(screen.getByLabelText("Host"), "localhost");
  await user.click(screen.getByRole("button", { name: "Simpan koneksi" }));
  await saved();
  await user.click(screen.getByRole("button", { name: "Uji koneksi" }));
  await screen.findByText("Koneksi berhasil.");
  await user.click(screen.getByRole("button", { name: "Hapus" }));
  await user.click(screen.getByRole("button", { name: "Hapus koneksi" }));
  await saved();
  await screen.findByText("Koneksi tidak ditemukan");
  const { connections } = await session.call<{ connections: { name: string }[] }>(
    "GET",
    "/connections",
  );
  expect(connections.some((connection) => connection.name === name + "Renamed")).toBe(false);
});

it("keeps the last administrator and its session intact after rejected mutations", async () => {
  const user = userEvent.setup();
  mount(<UsersWorkspace />);
  await user.type(await screen.findByRole("searchbox", { name: "Cari pengguna" }), "F10Admin");
  expect((screen.getByRole("button", { name: "Cabut admin" }) as HTMLButtonElement).disabled).toBe(
    true,
  );
  expect((screen.getByRole("button", { name: "Hapus" }) as HTMLButtonElement).disabled).toBe(true);
  await screen.findByText(/Administrator terakhir dilindungi/);
  const admin = await account("F10Admin");
  await expect(
    session.call("PATCH", `/users/${admin.id}`, { is_platform_admin: false }),
  ).rejects.toMatchObject({ status: 409 });
  await expect(session.call("DELETE", `/users/${admin.id}`)).rejects.toMatchObject({ status: 409 });
  expect((await account("F10Admin")).is_platform_admin).toBe(true);
  await session.call("GET", "/auth/me");
});

it("keeps an in-use target unchanged after delete and repoint are rejected", async () => {
  const user = userEvent.setup();
  const { connections } = await session.call<{
    connections: { id: string; name: string; database: string }[];
  }>("GET", "/connections");
  const target = connections.find(
    (item) => item.name === "F10 workflow target with a deliberately long connection name",
  );
  if (!target) throw new Error("Seed the real F10 workflow target before acceptance.");
  mount(<ConnectionsWorkspace />);
  await user.type(await screen.findByRole("searchbox", { name: "Cari koneksi" }), target.name);
  await user.click(screen.getByRole("button", { name: "Hapus" }));
  await user.click(screen.getByRole("button", { name: "Hapus koneksi" }));
  await screen.findByRole("alert");
  await user.click(screen.getByRole("button", { name: "Batal" }));
  await saved();
  await user.click(screen.getByRole("button", { name: "Edit" }));
  await user.clear(screen.getByLabelText("Database"));
  await user.type(screen.getByLabelText("Database"), targetDatabase);
  await user.click(screen.getByRole("button", { name: "Simpan koneksi" }));
  await screen.findByRole("alert");
  const updated = await session.call<{ connections: { id: string; database: string }[] }>(
    "GET",
    "/connections",
  );
  expect(updated.connections.find((item) => item.id === target.id)?.database).toBe(target.database);
});

it("rejects a real mutation without CSRF and denies non-admin platform pages", async () => {
  const response = await session.forward("/api/v1/groups", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ name: prefix + "NoCSRF" }),
  });
  expect(response.status).toBe(403);
  const noGrant = await new LiveSession().login("F10NoGrant", userPassword);
  const paths: string[] = [];
  vi.stubGlobal("fetch", (input: RequestInfo | URL, init?: RequestInit) => {
    paths.push(String(input));
    return noGrant.forward(String(input), init);
  });
  mount(<UsersWorkspace />);
  await screen.findByText("Akses ditolak");
  expect(paths).not.toContain("/api/v1/users");
  await expect(noGrant.call("GET", "/users")).rejects.toMatchObject({ status: 403 });
});
