// A person's workspaces, or those shared with them: each with its state, and its way in.
import { Link } from "expo-router";
import { Pressable, StyleSheet, Text, View } from "react-native";

import { Body, Button, colors, Row, Screen, Title } from "../ui/kit";
import { StatusMark, workspaceStatus } from "../ui/status";
import { branchOf, branchSaidByGuest, stateWord, type Workspace } from "../workspaces/words";

export function WorkspaceListView({
  workspaces,
  shared,
  onShared,
  onNew,
}: {
  workspaces: Workspace[];
  shared: boolean;
  onShared: (shared: boolean) => void;
  onNew: () => void;
}) {
  return (
    <Screen>
      <Title>Workspaces</Title>
      <Row>
        <Button title="Yours" kind={shared ? "plain" : "primary"} pressed={!shared} onPress={() => onShared(false)} />
        <Button title="Shared with you" kind={shared ? "primary" : "plain"} pressed={shared} onPress={() => onShared(true)} />
        {shared ? null : <Button title="New workspace" onPress={onNew} />}
      </Row>
      {workspaces.length === 0 ? (
        <Body muted>{shared ? "Nobody shares a workspace with you." : "You have no open workspace."}</Body>
      ) : null}
      {workspaces.map((ws) => (
        <Link key={ws.id} href={{ pathname: "/workspaces/[id]", params: { id: ws.id } }} asChild>
          <Pressable role="link" style={styles.item}>
            <View style={styles.head}>
              <Text style={styles.name}>{ws.name}</Text>
              <View style={styles.status}>
                <StatusMark kind={workspaceStatus(ws.state)} label={stateWord(ws.state)} />
                <Text style={styles.state}>{stateWord(ws.state)}</Text>
              </View>
            </View>
            <Text style={styles.detail}>
              {ws.repository}
              {branchOf(ws) ? ` · ${branchOf(ws)}${branchSaidByGuest(ws) ? " (as its guest said)" : ""}` : ""}
              {shared ? ` · ${ws.owner}'s, as ${ws.role}` : ""}
            </Text>
          </Pressable>
        </Link>
      ))}
    </Screen>
  );
}

const styles = StyleSheet.create({
  item: { padding: 12, borderWidth: 1, borderColor: colors.line, borderRadius: 6, gap: 4, backgroundColor: colors.raise },
  head: { flexDirection: "row", justifyContent: "space-between", gap: 8 },
  status: { flexDirection: "row", alignItems: "center", gap: 6 },
  name: { fontSize: 16, fontWeight: "600", color: colors.text },
  state: { fontSize: 14, color: colors.muted },
  detail: { fontSize: 13, color: colors.muted },
});
