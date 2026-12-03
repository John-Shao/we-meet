"""Group bot management — ``/api/v1.0/im/bots/``."""

# pylint: disable=redefined-outer-name,unused-argument,protected-access

import json
from datetime import timedelta
from unittest import mock

import pytest
from django.utils import timezone
from rest_framework.test import APIClient

from core import models
from core.factories import MembershipFactory, OrganizationFactory, UserFactory
from core.services.duo_im import DuoImTokenResponse

pytestmark = pytest.mark.django_db

CID = "11111111-1111-4111-8111-111111111111"
BASE = "/api/v1.0/im/bots/"


@pytest.fixture
def organization():
    """record_audit is org-scoped and no-ops without one."""
    return OrganizationFactory()


@pytest.fixture
def owner(organization):
    user = UserFactory()
    MembershipFactory(user=user, organization=organization)
    return user


@pytest.fixture
def member(organization):
    user = UserFactory()
    MembershipFactory(user=user, organization=organization)
    return user


@pytest.fixture
def duo_im(owner, member):
    """Stub duo_im: token issuing + the roster that decides who may do what."""
    with mock.patch("core.api.im.DuoImAdminClient") as ctor, mock.patch(
        "core.api.im_bots.im_bots.ensure_member"
    ), mock.patch("core.api.im_bots.im_bots.resolve_bot_uid") as resolve, mock.patch(
        "core.api.im_bots.utils.render_bot_avatar_swatch", return_value=""
    ), mock.patch(
        "core.api.im_bots.utils.generate_profile_image_get_url", return_value=""
    ):
        instance = mock.Mock()
        ctor.return_value = instance
        def _resolve_bot_uid(_client, bot):
            """Mirror the real function: mint AND backfill, or the delete path
            has no uid to take out of the conversation."""
            uid = f"01900000-0000-7000-8000-{bot.pk.hex[:12]}"
            models.ImBot.objects.filter(pk=bot.pk).update(im_uid=uid)
            bot.im_uid = uid
            return uid

        resolve.side_effect = _resolve_bot_uid

        # Keyed the way the code identifies a user (sub, falling back to pk) —
        # not by pk, or the owner check silently fails for everyone.
        def external_id(user):
            return str(user.sub) if getattr(user, "sub", None) else str(user.pk)

        uids = {
            external_id(owner): "01900000-0000-7000-8000-000000000001",
            external_id(member): "01900000-0000-7000-8000-000000000002",
        }

        def _issue(external_id, ttl_seconds):
            return DuoImTokenResponse(
                uid=uids.get(external_id, "01900000-0000-7000-8000-00000000000f"),
                token=f"token-for-{external_id}",
                expires_at=1781700000,
            )

        instance.issue_token.side_effect = _issue
        instance.get_members.return_value = [
            {"uid": uids[external_id(owner)], "role": "owner"},
            {"uid": uids[external_id(member)], "role": "member"},
        ]
        yield instance


def client_for(user):
    api = APIClient()
    api.force_login(user)
    return api


def create_bot(user, **overrides):
    payload = {"cid": CID, "name": "构建通知", "description": "CI 构建结果推送"}
    payload.update(overrides)
    return client_for(user).post(BASE, payload, format="json")


# ---- create ------------------------------------------------------------------


def test_owner_can_create_a_bot(owner, duo_im):
    response = create_bot(owner)
    assert response.status_code == 201, response.data
    body = response.data
    assert body["name"] == "构建通知"
    assert body["kind"] == "custom"
    assert body["webhook_url"].endswith(
        models.ImBotInstallation.objects.get().webhook_token
    )
    assert "/api/bot/v1/hook/" in body["webhook_url"]


def test_creating_a_bot_joins_it_to_the_conversation(owner, duo_im):
    """A bot that is not a member gets its sender silently rewritten by duo_im."""
    with mock.patch("core.api.im_bots.im_bots.ensure_member") as ensure:
        create_bot(owner)
    assert ensure.call_args[0][1] == CID
    assert ensure.call_args[1]["force"] is True


def test_creating_a_bot_leaves_a_system_trace_in_the_group(owner, duo_im):
    create_bot(owner)
    body = duo_im.post_message.call_args[1]["body"]
    assert "添加了机器人" in body
    assert duo_im.post_message.call_args[1]["content_type"] == "system"


def test_non_owner_cannot_create_a_bot(member, duo_im):
    """A webhook is a write credential for the whole group."""
    response = create_bot(member)
    assert response.status_code == 403
    assert not models.ImBot.objects.filter(kind=models.ImBotKindChoices.CUSTOM).exists()


def test_anonymous_cannot_create_a_bot():
    assert APIClient().post(BASE, {"cid": CID, "name": "x"}, format="json").status_code == 401


def test_creation_requires_a_name(owner, duo_im):
    assert create_bot(owner, name="   ").status_code == 400


def test_creation_rejects_an_overlong_name(owner, duo_im):
    assert create_bot(owner, name="名" * 33).status_code == 400


def test_creation_rejects_a_foreign_avatar_key(owner, duo_im):
    """Otherwise a bot could wear somebody's profile picture."""
    response = create_bot(owner, avatar_key=f"{owner.pk}/abcdef.png")
    assert response.status_code == 400


def test_creation_accepts_our_own_avatar_key(owner, duo_im):
    assert create_bot(owner, avatar_key="bot/abcdef1234.png").status_code == 201


def test_creation_rejects_a_malformed_ip_allowlist(owner, duo_im):
    assert create_bot(owner, ip_allowlist=["not-an-ip"]).status_code == 400


def test_creation_accepts_cidr_entries(owner, duo_im):
    response = create_bot(owner, ip_allowlist=["10.0.0.0/8", "203.0.113.9"])
    assert response.status_code == 201
    assert response.data["ip_allowlist"] == ["10.0.0.0/8", "203.0.113.9"]


def test_creation_caps_the_number_of_bots_per_conversation(owner, duo_im, settings):
    settings.BOT_CONFIGURATION = {
        **settings.BOT_CONFIGURATION,
        "max_bots_per_conversation": 1,
    }
    assert create_bot(owner).status_code == 201
    assert create_bot(owner, name="第二个").status_code == 400


def test_each_bot_gets_a_distinct_credential(owner, duo_im):
    first = create_bot(owner).data
    second = create_bot(owner, name="部署通知").data
    assert first["webhook_url"] != second["webhook_url"]


# ---- list / read -------------------------------------------------------------


def test_members_see_the_bot_but_not_its_credentials(owner, member, duo_im):
    create_bot(owner)
    response = client_for(member).get(f"{BASE}?cid={CID}")
    assert response.status_code == 200
    (row,) = response.data
    assert row["name"] == "构建通知"
    assert row["webhook_url"] is None
    assert row["keywords"] is None


def test_owner_sees_the_credentials_in_the_list(owner, duo_im):
    create_bot(owner)
    (row,) = client_for(owner).get(f"{BASE}?cid={CID}").data
    assert "/api/bot/v1/hook/" in row["webhook_url"]


def test_listing_requires_a_cid(owner, duo_im):
    assert client_for(owner).get(BASE).status_code == 400


def test_non_members_cannot_list(owner, duo_im):
    """duo_im refuses the roster to non-members, which is how we know."""
    from core.services.duo_im import DuoImBadResponseError

    create_bot(owner)
    outsider = UserFactory()
    duo_im.get_members.side_effect = DuoImBadResponseError("403")
    assert client_for(outsider).get(f"{BASE}?cid={CID}").status_code == 403


def test_secret_is_not_in_the_list_payload(owner, duo_im):
    create_bot(owner)
    (row,) = client_for(owner).get(f"{BASE}?cid={CID}").data
    assert "signing_secret" not in row


def test_owner_can_read_the_secret_and_it_is_audited(owner, duo_im):
    install_id = create_bot(owner).data["id"]
    response = client_for(owner).get(f"{BASE}{install_id}/secret/")
    assert response.status_code == 200
    assert response.data["secret"]
    assert models.AuditLog.objects.filter(
        action=models.AuditActionChoices.BOT_WEBHOOK_VIEW
    ).exists()


def test_non_owner_cannot_read_the_secret(owner, member, duo_im):
    install_id = create_bot(owner).data["id"]
    assert client_for(member).get(f"{BASE}{install_id}/secret/").status_code == 403


# ---- update ------------------------------------------------------------------


def test_owner_can_rename_and_set_gates(owner, duo_im):
    install_id = create_bot(owner).data["id"]
    response = client_for(owner).patch(
        f"{BASE}{install_id}/",
        {"name": "部署通知", "sign_verify_enabled": True, "keywords": ["部署"]},
        format="json",
    )
    assert response.status_code == 200
    assert response.data["name"] == "部署通知"
    assert response.data["sign_verify_enabled"] is True
    assert response.data["keywords"] == ["部署"]


def test_non_owner_cannot_update(owner, member, duo_im):
    install_id = create_bot(owner).data["id"]
    response = client_for(member).patch(
        f"{BASE}{install_id}/", {"name": "改名"}, format="json"
    )
    assert response.status_code == 403


def test_update_rejects_too_many_keywords(owner, duo_im):
    install_id = create_bot(owner).data["id"]
    response = client_for(owner).patch(
        f"{BASE}{install_id}/", {"keywords": [str(i) for i in range(11)]}, format="json"
    )
    assert response.status_code == 400


# ---- rotation ----------------------------------------------------------------


def test_resetting_the_secret_changes_it(owner, duo_im):
    install_id = create_bot(owner).data["id"]
    before = client_for(owner).get(f"{BASE}{install_id}/secret/").data["secret"]
    after = client_for(owner).post(f"{BASE}{install_id}/reset-secret/").data["secret"]
    assert before != after


def test_resetting_the_token_invalidates_the_old_url(owner, duo_im):
    created = create_bot(owner).data
    old_token = created["webhook_url"].rsplit("/", 1)[-1]
    install_id = created["id"]
    new_url = client_for(owner).post(f"{BASE}{install_id}/reset-token/").data["webhook_url"]
    assert new_url != created["webhook_url"]

    response = APIClient().post(
        f"/api/bot/v1/hook/{old_token}",
        {"msg_type": "text", "content": {"text": "hi"}},
        format="json",
    )
    assert response.status_code == 400
    assert response.json()["code"] == 19001


def test_non_owner_cannot_rotate(owner, member, duo_im):
    install_id = create_bot(owner).data["id"]
    assert client_for(member).post(f"{BASE}{install_id}/reset-secret/").status_code == 403


# ---- delete ------------------------------------------------------------------


def test_owner_can_remove_a_bot(owner, duo_im):
    install_id = create_bot(owner).data["id"]
    assert client_for(owner).delete(f"{BASE}{install_id}/").status_code == 204
    assert not models.ImBotInstallation.objects.exists()
    assert not models.ImBot.objects.filter(kind="custom").exists()


def test_removing_a_bot_takes_it_out_of_the_conversation(owner, duo_im):
    install_id = create_bot(owner).data["id"]
    client_for(owner).delete(f"{BASE}{install_id}/")
    duo_im.remove_members.assert_called_once()


def test_removing_a_bot_leaves_a_system_trace(owner, duo_im):
    install_id = create_bot(owner).data["id"]
    client_for(owner).delete(f"{BASE}{install_id}/")
    assert "移除了机器人" in duo_im.post_message.call_args[1]["body"]


def test_removed_bot_webhook_stops_working(owner, duo_im):
    created = create_bot(owner).data
    token = created["webhook_url"].rsplit("/", 1)[-1]
    client_for(owner).delete(f"{BASE}{created['id']}/")
    response = APIClient().post(
        f"/api/bot/v1/hook/{token}",
        {"msg_type": "text", "content": {"text": "hi"}},
        format="json",
    )
    assert response.json()["code"] == 19001


def test_non_owner_cannot_remove(owner, member, duo_im):
    install_id = create_bot(owner).data["id"]
    assert client_for(member).delete(f"{BASE}{install_id}/").status_code == 403


# ---- built-in assistants -----------------------------------------------------


@pytest.fixture
def builtin_install():
    bot = models.ImBot.objects.filter(kind=models.ImBotKindChoices.BUILTIN).first()
    assert bot is not None, "migration 0080 should have seeded the assistants"
    return models.ImBotInstallation.objects.create(bot=bot, cid=CID)


def test_builtin_assistants_are_seeded():
    slugs = set(
        models.ImBot.objects.filter(kind=models.ImBotKindChoices.BUILTIN).values_list(
            "slug", flat=True
        )
    )
    assert {"meeting-assistant", "calendar-assistant", "approval-assistant"} <= slugs


def test_builtin_cannot_be_deleted(owner, duo_im, builtin_install):
    """Deleting would switch off a product feature with no way back."""
    response = client_for(owner).delete(f"{BASE}{builtin_install.pk}/")
    assert response.status_code == 400
    assert models.ImBotInstallation.objects.filter(pk=builtin_install.pk).exists()


def test_builtin_can_be_silenced_reversibly(owner, duo_im, builtin_install):
    response = client_for(owner).patch(
        f"{BASE}{builtin_install.pk}/", {"is_active": False}, format="json"
    )
    assert response.status_code == 200
    assert response.data["is_active"] is False


def test_builtin_cannot_be_renamed(owner, duo_im, builtin_install):
    """Its identity is shared by every group; one group must not fork it."""
    original = builtin_install.bot.name
    client_for(owner).patch(f"{BASE}{builtin_install.pk}/", {"name": "我的助手"}, format="json")
    builtin_install.bot.refresh_from_db()
    assert builtin_install.bot.name == original


def test_builtin_has_no_webhook_to_rotate(owner, duo_im, builtin_install):
    assert client_for(owner).post(f"{BASE}{builtin_install.pk}/reset-token/").status_code == 400


# ---- avatar upload -----------------------------------------------------------


def test_avatar_upload_url_rejects_a_non_image(owner, duo_im):
    response = client_for(owner).post(
        f"{BASE}avatar-upload-url/",
        {"content_type": "application/zip", "size": 100},
        format="json",
    )
    assert response.status_code == 400


def test_avatar_upload_url_rejects_an_oversized_file(owner, duo_im):
    response = client_for(owner).post(
        f"{BASE}avatar-upload-url/",
        {"content_type": "image/png", "size": 50 * 1024 * 1024},
        format="json",
    )
    assert response.status_code == 400


def test_avatar_upload_url_is_scoped_to_the_bot_prefix(owner, duo_im):
    with mock.patch("core.api.im_bots.utils.generate_bot_avatar_upload_url") as gen:
        gen.return_value = {"upload_url": "https://x", "object_key": "bot/abc.png"}
        response = client_for(owner).post(
            f"{BASE}avatar-upload-url/",
            {"content_type": "image/png", "size": 1024},
            format="json",
        )
    assert response.status_code == 200
    assert response.data["object_key"].startswith("bot/")


# ---- 出站回调的配置(二期 A3)-------------------------------------------------


def _install_for(owner) -> models.ImBotInstallation:
    """建一个自定义机器人并取回它的安装 —— 与既有测试同一条路径。"""
    create_bot(owner)
    return models.ImBotInstallation.objects.filter(cid=CID).latest("created_at")


def test_the_owner_can_set_a_callback_url_and_a_secret_is_minted(owner, duo_im):
    install = _install_for(owner)
    """callback_secret 与 signing_secret 是**两把** —— 共用一把的话,任何能看到
    入站密钥的人都能伪造我们的出站调用。所以它是我们自己生成的,群主没填过。"""
    response = client_for(owner).patch(
        f"/api/v1.0/im/bots/{install.pk}/",
        {"callback_url": "https://ci.example.com/hook"},
        format="json",
    )
    assert response.status_code == 200
    install.refresh_from_db()
    assert install.callback_url == "https://ci.example.com/hook"
    assert install.callback_secret
    assert install.callback_secret != install.signing_secret


@pytest.mark.parametrize(
    ("url", "code"),
    [
        ("http://ci.example.com/hook", "scheme"),       # 只允许 https
        ("https://169.254.169.254/latest/", "address"), # 元数据(本部署实测可达)
        ("https://10.0.0.5/hook", "address"),           # 内网
        ("https://ci.example.com:22/hook", "port"),     # 端口白名单外
        ("ftp://ci.example.com/hook", "scheme"),
    ],
)
def test_a_blocked_callback_url_is_rejected_at_write_time(owner, duo_im, url, code):
    install = _install_for(owner)
    """写入时就校验,群主当场看到报错 —— 而不是配完之后每次点击都静默失败。

    ``code`` 是前端用来映射中文的机器可读分类(``bots.callback.urlError.*``)。
    钉住它是因为「报错了」和「群主看得懂报的什么错」是两件事:少了它前端只能
    显示后端那句英文,那正是这条测试要防的退化。
    """
    response = client_for(owner).patch(
        f"/api/v1.0/im/bots/{install.pk}/", {"callback_url": url}, format="json"
    )
    assert response.status_code == 400
    assert response.data["code"] == code
    # 分类之外的东西一个字都不能回 —— 上游细节是 SSRF 的信息回传通道。
    assert "callback_url" in response.data
    install.refresh_from_db()
    assert install.callback_url == ""


def test_changing_the_url_re_enables_a_self_disabled_callback(owner, duo_im):
    install = _install_for(owner)
    """连续失败会自动停用。群主修好地址后必须能自己恢复,不然只能靠猜。"""
    install.callback_url = "https://old.example.com/hook"
    install.callback_enabled = False
    install.callback_failure_count = 20
    install.save()

    client_for(owner).patch(
        f"/api/v1.0/im/bots/{install.pk}/",
        {"callback_url": "https://new.example.com/hook"},
        format="json",
    )
    install.refresh_from_db()
    assert install.callback_enabled is True
    assert install.callback_failure_count == 0


def test_the_callback_secret_is_never_serialized(owner, duo_im):
    install = _install_for(owner)
    """与 signing_secret 同档:要看得走单独的凭据接口。"""
    install.callback_url = "https://ci.example.com/hook"
    install.callback_secret = "super-secret-callback-value"
    install.save()
    response = client_for(owner).get(f"/api/v1.0/im/bots/{install.pk}/")
    assert "super-secret-callback-value" not in json.dumps(response.data)


def test_the_callback_secret_can_actually_be_rotated(owner, duo_im):
    """这把密钥原先**只能铸一次** —— 第一次配回调地址时生成,之后没有任何代码
    路径能改它。而设计文档里写着「轮换 = 断掉外部积累的行为画像」,等于承诺了
    一个做不到的动作。泄露之后只能做数据库手术。
    """
    install = _install_for(owner)
    install.callback_url = "https://ci.example.com/hook"
    install.callback_secret = "the-leaked-one"
    install.save()

    response = client_for(owner).post(
        f"/api/v1.0/im/bots/{install.pk}/rotate-callback-secret/"
    )
    assert response.status_code == 200
    install.refresh_from_db()
    assert install.callback_secret != "the-leaked-one"
    # 新值当场回给群主 —— 轮换了却不告诉对方新值,等于直接弄坏他的集成。
    assert response.data["secret"] == install.callback_secret
    # 入站那把不该被顺手动了:两把用途相反,轮换节奏本来就该独立。
    assert install.signing_secret


def test_rotating_the_callback_secret_changes_every_pseudonym(owner, duo_im):
    """**这是特性,不是副作用**:假名派生自这把密钥,所以轮换 = 让外部服务已经
    攒下的行为画像整体作废。代价是对方按 ``actor.id`` 做的去重和限流要重来 ——
    所以确认文案必须说这件事,不能只说「旧签名会失效」。
    """
    from core.services import bot_callback  # noqa: PLC0415

    install = _install_for(owner)
    install.callback_url = "https://ci.example.com/hook"
    install.callback_secret = "before"
    install.save()
    before = bot_callback.actor_pseudonym(install.callback_secret, owner.pk)

    client_for(owner).post(f"/api/v1.0/im/bots/{install.pk}/rotate-callback-secret/")
    install.refresh_from_db()
    assert bot_callback.actor_pseudonym(install.callback_secret, owner.pk) != before


def test_rotating_without_a_callback_configured_is_a_404_not_a_fresh_key(owner, duo_im):
    """没配地址时这把密钥根本没铸出来,没有可轮换的东西。

    这里铸一把新的会更糟:群主会拿到一个看起来能用、实际上永远不会被用到的
    密钥,并把它抄进对方的配置里。
    """
    install = _install_for(owner)
    assert not install.callback_url
    response = client_for(owner).post(
        f"/api/v1.0/im/bots/{install.pk}/rotate-callback-secret/"
    )
    assert response.status_code == 404
    install.refresh_from_db()
    assert install.callback_secret == ""


def test_rotating_writes_an_audit_row_saying_which_key(owner, duo_im):
    """复用 BOT_SECRET_RESET(新动作要迁移),用 metadata 记「哪一把」。"""
    install = _install_for(owner)
    install.callback_url = "https://ci.example.com/hook"
    install.callback_secret = "before"
    install.save()

    client_for(owner).post(f"/api/v1.0/im/bots/{install.pk}/rotate-callback-secret/")
    row = models.AuditLog.objects.filter(
        action=models.AuditActionChoices.BOT_SECRET_RESET
    ).latest("created_at")
    assert row.metadata.get("credential") == "callback"
    # 密钥本身绝不进审计行 —— 审计要回答「谁动了它」,不是「它变成了什么」。
    install.refresh_from_db()
    assert install.callback_secret not in json.dumps(row.metadata)


def test_sending_the_clickers_name_is_off_until_the_owner_turns_it_on(owner, duo_im):
    install = _install_for(owner)
    """webhook 是群主配的,但点按钮的是每个成员。"""
    assert install.callback_include_identity is False
    client_for(owner).patch(
        f"/api/v1.0/im/bots/{install.pk}/",
        {"callback_include_identity": True},
        format="json",
    )
    install.refresh_from_db()
    assert install.callback_include_identity is True


# ---- 群主看得到的失败分类(二期 A3 UI)-----------------------------------------


def _clicked(install, *, state: str, error: str = "", age_seconds: int = 0, mid: int):
    """在这个安装下造一次带回调结果的点击。"""
    card = models.ImCardMessage.objects.create(
        mid=mid,
        cid=CID,
        installation=install,
        buttons={"b0": {"text": "同意", "action": "callback", "block": "a0"}},
        expires_at=timezone.now() + timedelta(days=30),
    )
    action = models.ImCardAction.objects.create(
        card=card,
        block="a0",
        button_id="b0",
        user=UserFactory(),
        resolves=True,
        callback_state=state,
        callback_error=error,
    )
    if age_seconds:
        # created_at 是 auto_now_add,只能事后改。
        models.ImCardAction.objects.filter(pk=action.pk).update(
            created_at=timezone.now() - timedelta(seconds=age_seconds)
        )
    return action


def _with_callback(owner) -> models.ImBotInstallation:
    install = _install_for(owner)
    install.callback_url = "https://ci.example.com/hook"
    install.save()
    return install


@pytest.mark.parametrize(
    ("category", "bucket"),
    [
        ("timeout", "timeout"),
        ("refused", "refused"),
        ("upstream_error", "refused"),
        ("too_large", "refused"),
        ("unreachable", "unreachable"),
        ("dns", "unreachable"),
        ("address", "blocked"),
        ("redirect", "blocked"),
        ("scheme", "blocked"),
        ("port", "blocked"),
        # 认不出的分类也是失败,不能显示成正常。
        ("something-new", "refused"),
    ],
)
def test_the_owner_sees_a_bucket_not_the_raw_category(owner, duo_im, category, bucket):
    """群主看到的每一档都要对应一个不同的动作:等一会儿 / 找对方 / 查网络 /
    改地址。而**绝不外露上游响应原文** —— 那是 SSRF 的信息回传通道。"""
    install = _with_callback(owner)
    _clicked(install, state="failed", error=category, mid=9001)
    response = client_for(owner).get(f"{BASE}?cid={CID}")
    assert response.data[0]["callback_last_error"] == bucket


def test_a_later_success_clears_the_earlier_failure(owner, duo_im):
    """看的是**最近一次回调的结果**,不是「最近一次失败」 —— 否则上一次已经
    成功了还挂着三天前的「超时」,群主会去改一个其实没坏的地址。"""
    install = _with_callback(owner)
    _clicked(install, state="failed", error="timeout", age_seconds=600, mid=9002)
    _clicked(install, state="done", mid=9003)
    response = client_for(owner).get(f"{BASE}?cid={CID}")
    assert response.data[0]["callback_last_error"] == ""


def test_a_pending_callback_that_never_came_back_reads_as_a_timeout(owner, duo_im):
    """Celery 停摆时那些行永远不会变成 failed。群主看到的必须是「超时」而不是
    「一切正常」 —— 这就是惰性判定不引入 beat schedule 的兑现点。"""
    install = _with_callback(owner)
    _clicked(install, state="pending", age_seconds=600, mid=9004)
    response = client_for(owner).get(f"{BASE}?cid={CID}")
    assert response.data[0]["callback_last_error"] == "timeout"


def test_a_callback_still_in_flight_is_not_a_failure(owner, duo_im):
    install = _with_callback(owner)
    _clicked(install, state="pending", age_seconds=5, mid=9005)
    response = client_for(owner).get(f"{BASE}?cid={CID}")
    assert response.data[0]["callback_last_error"] == ""


def test_the_owner_can_read_the_callback_secret_so_the_receiver_can_verify_us(
    owner, duo_im
):
    """**没有这条,出站签名就只是装饰。** 我们给每次回调签了
    `X-WeMeet-Signature`,接收方拿不到密钥就验不了,只能退回「URL 保密」——
    而那正是签名本来要替换掉的东西。"""
    install = _install_for(owner)
    client_for(owner).patch(
        f"{BASE}{install.pk}/",
        {"callback_url": "https://ci.example.com/hook"},
        format="json",
    )
    install.refresh_from_db()
    response = client_for(owner).get(f"{BASE}{install.pk}/callback-secret/")
    assert response.status_code == 200
    assert response.data["secret"] == install.callback_secret


def test_the_two_secrets_are_different_and_read_through_different_doors(owner, duo_im):
    """入站密钥泄露 = 别人能冒充第三方往群里发;出站密钥泄露 = 别人能冒充我们
    去敲第三方。合并成一个接口会让它们一起被看到、一起记一条审计,而审计要
    回答的正是「谁看了哪一把」。"""
    install = _install_for(owner)
    client_for(owner).patch(
        f"{BASE}{install.pk}/",
        {"callback_url": "https://ci.example.com/hook"},
        format="json",
    )
    inbound = client_for(owner).get(f"{BASE}{install.pk}/secret/").data["secret"]
    outbound = client_for(owner).get(f"{BASE}{install.pk}/callback-secret/").data["secret"]
    assert inbound != outbound


def test_reading_the_callback_secret_before_configuring_one_is_a_404_not_an_empty_string(
    owner, duo_im
):
    """空串会被当成一把合法密钥抄进对方的配置里。"""
    install = _install_for(owner)
    assert client_for(owner).get(f"{BASE}{install.pk}/callback-secret/").status_code == 404


def test_non_owner_cannot_read_the_callback_secret(owner, member, duo_im):
    install = _install_for(owner)
    client_for(owner).patch(
        f"{BASE}{install.pk}/",
        {"callback_url": "https://ci.example.com/hook"},
        format="json",
    )
    assert (
        client_for(member).get(f"{BASE}{install.pk}/callback-secret/").status_code == 403
    )


def test_reading_the_callback_secret_is_audited(owner, duo_im):
    install = _install_for(owner)
    client_for(owner).patch(
        f"{BASE}{install.pk}/",
        {"callback_url": "https://ci.example.com/hook"},
        format="json",
    )
    before = models.AuditLog.objects.filter(
        action=models.AuditActionChoices.BOT_WEBHOOK_VIEW
    ).count()
    client_for(owner).get(f"{BASE}{install.pk}/callback-secret/")
    after = models.AuditLog.objects.filter(
        action=models.AuditActionChoices.BOT_WEBHOOK_VIEW
    ).count()
    assert after == before + 1


def test_members_get_null_for_the_callback_fields_like_every_other_credential(
    owner, member, duo_im
):
    """回调地址和失败分类都是配置,不是公共信息 —— 与 webhook_url 同档。"""
    install = _with_callback(owner)
    _clicked(install, state="failed", error="refused", mid=9006)
    (row,) = client_for(member).get(f"{BASE}?cid={CID}").data
    assert row["callback_url"] is None
    assert row["callback_include_identity"] is None
    assert row["callback_last_error"] is None
