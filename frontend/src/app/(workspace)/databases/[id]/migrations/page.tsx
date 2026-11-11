import type { Metadata } from "next";
import { MigrationWorkspace } from "@/components/migration-workspace";

export const metadata: Metadata = { title: "Migration" };

export default async function MigrationsPage({ params }: { params: Promise<{ id: string }> }) {
  const { id } = await params;
  return <MigrationWorkspace id={id} />;
}
