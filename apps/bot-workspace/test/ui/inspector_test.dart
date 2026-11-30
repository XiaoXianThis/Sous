import 'package:bot_workspace/ui/inspector.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';

void main() {
  testWidgets('InspectorPane shows evidence-backed tree, outcomes and isolated quote/close actions',
      (tester) async {
    var quotes = 0;
    var closes = 0;
    await tester.pumpWidget(
      MaterialApp(
        home: Scaffold(
          body: InspectorPane(
            title: '发版 v2.3',
            owner: '项目总监',
            tasks: <InspectorTask>[
              const InspectorTask(
                id: 'release',
                title: '发版总任务',
                status: '进行中',
              ),
              InspectorTask(
                id: 'test-lead',
                title: '测试组长',
                status: '完成',
                parentId: 'release',
                detail: '报告已交付',
                onQuote: () => quotes++,
              ),
              const InspectorTask(
                id: 'orphan',
                title: '孤立发现',
                status: '待确认',
                parentId: 'missing-parent',
              ),
            ],
            transfers: const <InspectorTransfer>[
              InspectorTransfer(title: '主管 → 项目总监', detail: '交接发版范围'),
            ],
            outcomes: const <Widget>[Text('验证证据：无 Git 空目录')],
            blocker: '等待用户拍板',
            onClose: () => closes++,
          ),
        ),
      ),
    );

    expect(find.text('发版 v2.3'), findsOneWidget);
    expect(find.text('项目总监'), findsOneWidget);
    expect(find.text('阻塞：等待用户拍板'), findsOneWidget);
    expect(find.text('测试组长'), findsOneWidget);
    expect(find.textContaining('报告已交付'), findsOneWidget);
    expect(find.text('主管 → 项目总监'), findsOneWidget);
    expect(find.text('交接发版范围'), findsOneWidget);
    expect(find.text('验证证据：无 Git 空目录'), findsOneWidget);
    // 状态形状之外仍保留状态文字，灰度下也能辨认。
    expect(find.text('进行中'), findsOneWidget);
    expect(find.text('完成'), findsOneWidget);
    expect(find.text('待确认'), findsOneWidget);

    expect(
      find.text('未找到可证实的父节点 missing-parent，归属未知'),
      findsOneWidget,
    );
    expect(find.text('引用此发现'), findsOneWidget);
    await tester.tap(find.text('引用此发现'));
    await tester.pump();
    expect(quotes, 1);

    await tester.tap(find.byTooltip('收起'));
    await tester.pump();
    expect(closes, 1);
  });

  testWidgets('InspectorPane keeps cyclic tasks visible without inventing a root',
      (tester) async {
    await tester.pumpWidget(
      MaterialApp(
        home: Scaffold(
          body: InspectorPane(
            title: '任务树待核对',
            owner: '项目总监',
            tasks: const <InspectorTask>[
              InspectorTask(id: 'a', title: '甲', status: '未知', parentId: 'b'),
              InspectorTask(id: 'b', title: '乙', status: '未知', parentId: 'a'),
            ],
            onClose: () {},
          ),
        ),
      ),
    );

    expect(find.text('甲'), findsOneWidget);
    expect(find.text('乙'), findsOneWidget);
    expect(find.text('父子关系成环，未推断归属'), findsNWidgets(2));
    expect(find.text('未知'), findsNWidgets(2));
    expect(find.text('引用此发现'), findsNothing);
  });

  testWidgets('InspectorPane maps exact 等待决定 to a warning pending mark', (tester) async {
    await tester.pumpWidget(
      MaterialApp(
        home: Scaffold(
          body: InspectorPane(
            title: '发布范围',
            owner: '项目负责人',
            tasks: const <InspectorTask>[
              InspectorTask(id: 'lead', title: '发布组长', status: '等待决定'),
            ],
            onClose: () {},
          ),
        ),
      ),
    );

    expect(find.text('等待决定'), findsOneWidget);
    final mark = tester.widget<Icon>(find.byIcon(Icons.error_outline));
    expect(mark.color, const Color(0xFFB07A17));
    expect(find.byIcon(Icons.radio_button_unchecked), findsNothing);
  });
}
